package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

func TestRealtimeWebRTCUpstreamErrorPreservesProviderResponse(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusUnauthorized)
	resp.SetBodyString(`{"error":{"message":"Invalid realtime token","type":"invalid_request_error","code":"invalid_realtime_token","param":"token"}}`)

	bifrostErr := provider.realtimeWebRTCUpstreamError(ctx, &resp)
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != fasthttp.StatusUnauthorized {
		t.Fatalf("status = %v, want %d", bifrostErr.StatusCode, fasthttp.StatusUnauthorized)
	}
	if bifrostErr.Error == nil || bifrostErr.Error.Message != "Invalid realtime token" {
		t.Fatalf("error = %#v", bifrostErr.Error)
	}
	if bifrostErr.Error.Type == nil || *bifrostErr.Error.Type != "invalid_request_error" {
		t.Fatalf("error type = %v", bifrostErr.Error.Type)
	}
	if bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "invalid_realtime_token" {
		t.Fatalf("error code = %v", bifrostErr.Error.Code)
	}
	if bifrostErr.ExtraFields.RoutingInfo.Provider != schemas.OpenAI || bifrostErr.ExtraFields.RequestType != schemas.RealtimeRequest {
		t.Fatalf("extra fields = %#v", bifrostErr.ExtraFields)
	}
	if bifrostErr.ExtraFields.Provider != schemas.OpenAI { //nolint:staticcheck // deprecated field must stay in sync for backward compatibility
		t.Fatalf("deprecated provider = %v, want %v", bifrostErr.ExtraFields.Provider, schemas.OpenAI)
	}
	if bifrostErr.ExtraFields.RawResponse != nil {
		t.Fatalf("raw response = %#v, want nil", bifrostErr.ExtraFields.RawResponse)
	}
}

func TestExtractRealtimeTurnUsageSupportsTranscriptionCompletion(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	usage := provider.ExtractRealtimeTurnUsage([]byte(`{
		"type":"conversation.item.input_audio_transcription.completed",
		"usage":{
			"type":"tokens",
			"total_tokens":11,
			"input_tokens":7,
			"output_tokens":4,
			"input_token_details":{"text_tokens":2,"audio_tokens":5},
			"output_token_details":{"text_tokens":4}
		}
	}`))
	if usage == nil {
		t.Fatal("expected transcription usage")
	}
	if usage.PromptTokens != 7 || usage.CompletionTokens != 4 || usage.TotalTokens != 11 {
		t.Fatalf("usage = %+v, want input=7 output=4 total=11", usage)
	}
	if usage.PromptTokensDetails == nil || usage.PromptTokensDetails.AudioTokens != 5 {
		t.Fatalf("prompt token details = %+v, want audio_tokens=5", usage.PromptTokensDetails)
	}
}

func TestExtractRealtimeTurnUsageSupportsDurationTranscriptionCompletion(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	usage := provider.ExtractRealtimeTurnUsage([]byte(`{
		"type":"conversation.item.input_audio_transcription.completed",
		"usage":{"type":"duration","seconds":3.4}
	}`))
	if usage == nil || usage.AudioSeconds == nil || *usage.AudioSeconds != 3.4 {
		t.Fatalf("usage = %+v, want audio_seconds=3.4", usage)
	}
	if usage.PromptTokens != 0 || usage.CompletionTokens != 0 || usage.TotalTokens != 0 {
		t.Fatalf("usage = %+v, want zero token counts", usage)
	}
}

func TestRealtimeWebSocketURL(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{networkConfig: schemas.NetworkConfig{BaseURL: "https://api.openai.com"}}
	if got, err := provider.RealtimeWebSocketURL(nil, schemas.Key{}, "gpt-4o transcribe", ""); err != nil || got != "wss://api.openai.com/v1/realtime?model=gpt-4o+transcribe" {
		t.Fatalf("RealtimeWebSocketURL() = %q, %v", got, err)
	}
	if got, err := provider.RealtimeWebSocketURL(nil, schemas.Key{}, "gpt-4o transcribe", "transcription"); err != nil || got != "wss://api.openai.com/v1/realtime?intent=transcription" {
		t.Fatalf("RealtimeWebSocketURL() = %q, %v", got, err)
	}
}

func TestNormalizeRealtimeClientSecretRequest(t *testing.T) {
	t.Parallel()

	body, model, bifrostErr := NormalizeRealtimeClientSecretRequest(
		json.RawMessage(`{"model":"openai/gpt-4o-realtime-preview","voice":"alloy"}`),
		schemas.OpenAI,
	)
	if bifrostErr != nil {
		t.Fatalf("NormalizeRealtimeClientSecretRequest() error = %v", bifrostErr)
	}
	if model != "gpt-4o-realtime-preview" {
		t.Fatalf("model = %q, want %q", model, "gpt-4o-realtime-preview")
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("failed to unmarshal normalized body: %v", err)
	}
	if _, ok := payload["model"]; ok {
		t.Fatal("top-level model should be removed after normalization")
	}

	var session map[string]any
	if err := json.Unmarshal(payload["session"], &session); err != nil {
		t.Fatalf("failed to unmarshal session: %v", err)
	}
	if session["model"] != "gpt-4o-realtime-preview" {
		t.Fatalf("session.model = %v, want %q", session["model"], "gpt-4o-realtime-preview")
	}
	if session["type"] != "realtime" {
		t.Fatalf("session.type = %v, want %q", session["type"], "realtime")
	}
}

func TestNormalizeRealtimeClientSecretRequestGATranscriptionSession(t *testing.T) {
	t.Parallel()

	body, model, bifrostErr := NormalizeRealtimeClientSecretRequest(
		json.RawMessage(`{"session":{"type":"transcription","audio":{"input":{"transcription":{"model":"openai/gpt-4o-transcribe","language":"en"},"format":{"type":"audio/pcm","rate":24000}}}}}`),
		schemas.OpenAI,
	)
	if bifrostErr != nil {
		t.Fatalf("NormalizeRealtimeClientSecretRequest() error = %v", bifrostErr)
	}
	if model != "gpt-4o-transcribe" {
		t.Fatalf("model = %q, want %q", model, "gpt-4o-transcribe")
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("failed to unmarshal normalized body: %v", err)
	}

	var session map[string]json.RawMessage
	if err := json.Unmarshal(payload["session"], &session); err != nil {
		t.Fatalf("failed to unmarshal session: %v", err)
	}
	if _, hasModel := session["model"]; hasModel {
		t.Fatal("transcription-type session must not gain a top-level session.model field — not part of RealtimeTranscriptionSessionCreateRequestGA")
	}
	var sessionType string
	if err := json.Unmarshal(session["type"], &sessionType); err != nil || sessionType != "transcription" {
		t.Fatalf("session.type = %v, want %q", session["type"], "transcription")
	}

	var audio map[string]json.RawMessage
	if err := json.Unmarshal(session["audio"], &audio); err != nil {
		t.Fatalf("failed to unmarshal session.audio: %v", err)
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal(audio["input"], &input); err != nil {
		t.Fatalf("failed to unmarshal session.audio.input: %v", err)
	}
	var transcription map[string]any
	if err := json.Unmarshal(input["transcription"], &transcription); err != nil {
		t.Fatalf("failed to unmarshal session.audio.input.transcription: %v", err)
	}
	if transcription["model"] != "gpt-4o-transcribe" {
		t.Fatalf("session.audio.input.transcription.model = %v, want %q (provider prefix must be stripped)", transcription["model"], "gpt-4o-transcribe")
	}
	if transcription["language"] != "en" {
		t.Fatalf("session.audio.input.transcription.language = %v, want %q (sibling fields must survive)", transcription["language"], "en")
	}
	if _, hasFormat := input["format"]; !hasFormat {
		t.Fatal("session.audio.input.format must survive normalization")
	}
}

func TestNormalizeRealtimeClientSecretRequestGATranscriptionSessionNoExplicitType(t *testing.T) {
	t.Parallel()

	body, model, bifrostErr := NormalizeRealtimeClientSecretRequest(
		json.RawMessage(`{"session":{"audio":{"input":{"transcription":{"model":"openai/whisper-1"}}}}}`),
		schemas.OpenAI,
	)
	if bifrostErr != nil {
		t.Fatalf("NormalizeRealtimeClientSecretRequest() error = %v", bifrostErr)
	}
	if model != "whisper-1" {
		t.Fatalf("model = %q, want %q", model, "whisper-1")
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("failed to unmarshal normalized body: %v", err)
	}
	var session map[string]json.RawMessage
	if err := json.Unmarshal(payload["session"], &session); err != nil {
		t.Fatalf("failed to unmarshal session: %v", err)
	}
	var sessionType string
	if err := json.Unmarshal(session["type"], &sessionType); err != nil || sessionType != "transcription" {
		t.Fatalf("session.type = %v, want %q (must be inferred and set even when the client omitted it)", session["type"], "transcription")
	}
	if _, hasModel := session["model"]; hasModel {
		t.Fatal("transcription-type session must not gain a top-level session.model field")
	}
}

// TestNormalizeRealtimeClientSecretRequestLegacyRootModelWithTranscriptionSibling
// is a regression test for a codex-review-caught bug: a full realtime
// session using the legacy top-level "model" field, with live input-audio
// transcription enabled as a sibling feature, must keep its real
// conversational model and must not be reclassified as a transcription-only
// session.
func TestNormalizeRealtimeClientSecretRequestLegacyRootModelWithTranscriptionSibling(t *testing.T) {
	t.Parallel()

	body, model, bifrostErr := NormalizeRealtimeClientSecretRequest(
		json.RawMessage(`{"model":"openai/gpt-4o-realtime-preview","session":{"audio":{"input":{"transcription":{"model":"openai/whisper-1"}}}}}`),
		schemas.OpenAI,
	)
	if bifrostErr != nil {
		t.Fatalf("NormalizeRealtimeClientSecretRequest() error = %v", bifrostErr)
	}
	if model != "gpt-4o-realtime-preview" {
		t.Fatalf("model = %q, want %q (the real conversational model, not the transcription sibling's)", model, "gpt-4o-realtime-preview")
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("failed to unmarshal normalized body: %v", err)
	}
	var session map[string]json.RawMessage
	if err := json.Unmarshal(payload["session"], &session); err != nil {
		t.Fatalf("failed to unmarshal session: %v", err)
	}
	var sessionModel string
	if err := json.Unmarshal(session["model"], &sessionModel); err != nil || sessionModel != "gpt-4o-realtime-preview" {
		t.Fatalf("session.model = %v, want %q", session["model"], "gpt-4o-realtime-preview")
	}
	var sessionType string
	if err := json.Unmarshal(session["type"], &sessionType); err != nil || sessionType != "realtime" {
		t.Fatalf("session.type = %v, want %q (must not be reclassified as transcription)", session["type"], "realtime")
	}
	// The transcription sibling's model survives, with its provider prefix
	// stripped by StripNestedModelPrefixes (existing behavior for all nested
	// model fields in a full session, unrelated to which model is used for
	// routing) — it's a different model than the routing one, just no longer
	// carrying a Bifrost-style provider prefix upstream wouldn't understand.
	var audio map[string]json.RawMessage
	if err := json.Unmarshal(session["audio"], &audio); err != nil {
		t.Fatalf("failed to unmarshal session.audio: %v", err)
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal(audio["input"], &input); err != nil {
		t.Fatalf("failed to unmarshal session.audio.input: %v", err)
	}
	var transcription map[string]any
	if err := json.Unmarshal(input["transcription"], &transcription); err != nil {
		t.Fatalf("failed to unmarshal session.audio.input.transcription: %v", err)
	}
	if transcription["model"] != "whisper-1" {
		t.Fatalf("session.audio.input.transcription.model = %v, want %q (sibling config survives, prefix stripped, unrelated to routing)", transcription["model"], "whisper-1")
	}
}

// TestNormalizeRealtimeClientSecretRequestTranscriptionTypeDropsStaleSessionModel
// is a regression test for a codex-review-caught bug: when a permissive
// client sends both session.type=="transcription" AND a stray top-level
// session.model, the transcription branch must delete it rather than leave
// an un-stripped, schema-invalid field in the wire body.
func TestNormalizeRealtimeClientSecretRequestTranscriptionTypeDropsStaleSessionModel(t *testing.T) {
	t.Parallel()

	body, model, bifrostErr := NormalizeRealtimeClientSecretRequest(
		json.RawMessage(`{"session":{"type":"transcription","model":"openai/gpt-4o-transcribe","audio":{"input":{"transcription":{}}}}}`),
		schemas.OpenAI,
	)
	if bifrostErr != nil {
		t.Fatalf("NormalizeRealtimeClientSecretRequest() error = %v", bifrostErr)
	}
	if model != "gpt-4o-transcribe" {
		t.Fatalf("model = %q, want %q", model, "gpt-4o-transcribe")
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("failed to unmarshal normalized body: %v", err)
	}
	var session map[string]json.RawMessage
	if err := json.Unmarshal(payload["session"], &session); err != nil {
		t.Fatalf("failed to unmarshal session: %v", err)
	}
	if _, hasModel := session["model"]; hasModel {
		t.Fatal("stray session.model must be deleted for a transcription-type session, not left un-stripped in the wire body")
	}
}

func TestNormalizeRealtimeClientSecretRequestUsesDefaultProvider(t *testing.T) {
	t.Parallel()

	body, model, bifrostErr := NormalizeRealtimeClientSecretRequest(
		json.RawMessage(`{"session":{"model":"gpt-4o-realtime-preview"}}`),
		schemas.OpenAI,
	)
	if bifrostErr != nil {
		t.Fatalf("NormalizeRealtimeClientSecretRequest() error = %v", bifrostErr)
	}
	if model != "gpt-4o-realtime-preview" {
		t.Fatalf("model = %q, want %q", model, "gpt-4o-realtime-preview")
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("failed to unmarshal normalized body: %v", err)
	}

	var session map[string]any
	if err := json.Unmarshal(payload["session"], &session); err != nil {
		t.Fatalf("failed to unmarshal session: %v", err)
	}
	if session["model"] != "gpt-4o-realtime-preview" {
		t.Fatalf("session.model = %v, want %q", session["model"], "gpt-4o-realtime-preview")
	}
	if session["type"] != "realtime" {
		t.Fatalf("session.type = %v, want %q", session["type"], "realtime")
	}
}

func TestToProviderRealtimeEventSerializesTopLevelClientFields(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	contentIndex, err := json.Marshal(0)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	audioEndMS, err := json.Marshal(640)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	out, err := provider.ToProviderRealtimeEvent(&schemas.BifrostRealtimeEvent{
		Type: schemas.RealtimeEventType("conversation.item.truncate"),
		ExtraParams: map[string]json.RawMessage{
			"item_id":       json.RawMessage(`"item_123"`),
			"content_index": contentIndex,
			"audio_end_ms":  audioEndMS,
		},
	})
	if err != nil {
		t.Fatalf("ToProviderRealtimeEvent() error = %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if payload["type"] != "conversation.item.truncate" {
		t.Fatalf("type = %v, want %q", payload["type"], "conversation.item.truncate")
	}
	if payload["item_id"] != "item_123" {
		t.Fatalf("item_id = %v, want %q", payload["item_id"], "item_123")
	}
	if payload["content_index"] != float64(0) {
		t.Fatalf("content_index = %v, want 0", payload["content_index"])
	}
	if payload["audio_end_ms"] != float64(640) {
		t.Fatalf("audio_end_ms = %v, want 640", payload["audio_end_ms"])
	}
}

func TestToBifrostRealtimeEventParsesTopLevelClientFields(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	event, err := provider.ToBifrostRealtimeEvent(json.RawMessage(`{"type":"conversation.item.truncate","item_id":"item_123","content_index":0,"audio_end_ms":640}`))
	if err != nil {
		t.Fatalf("ToBifrostRealtimeEvent() error = %v", err)
	}
	var itemID string
	if err := json.Unmarshal(event.ExtraParams["item_id"], &itemID); err != nil {
		t.Fatalf("json.Unmarshal(item_id) error = %v", err)
	}
	if itemID != "item_123" {
		t.Fatalf("item_id = %q, want %q", itemID, "item_123")
	}
	var contentIndex int
	if err := json.Unmarshal(event.ExtraParams["content_index"], &contentIndex); err != nil {
		t.Fatalf("json.Unmarshal(content_index) error = %v", err)
	}
	if contentIndex != 0 {
		t.Fatalf("content_index = %d, want 0", contentIndex)
	}
	var audioEndMS int
	if err := json.Unmarshal(event.ExtraParams["audio_end_ms"], &audioEndMS); err != nil {
		t.Fatalf("json.Unmarshal(audio_end_ms) error = %v", err)
	}
	if audioEndMS != 640 {
		t.Fatalf("audio_end_ms = %d, want 640", audioEndMS)
	}
}

func TestToBifrostRealtimeEventParsesCompletedInputAudioTranscript(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	event, err := provider.ToBifrostRealtimeEvent(json.RawMessage(`{"type":"conversation.item.input_audio_transcription.completed","event_id":"evt_123","item_id":"item_123","content_index":0,"transcript":"Who are you?"}`))
	if err != nil {
		t.Fatalf("ToBifrostRealtimeEvent() error = %v", err)
	}

	var transcript string
	if err := json.Unmarshal(event.ExtraParams["transcript"], &transcript); err != nil {
		t.Fatalf("json.Unmarshal(transcript) error = %v", err)
	}
	if transcript != "Who are you?" {
		t.Fatalf("transcript = %q, want %q", transcript, "Who are you?")
	}
}

func TestToBifrostRealtimeEventParsesModernOutputTextDelta(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	event, err := provider.ToBifrostRealtimeEvent(json.RawMessage(`{
		"type":"response.output_text.delta",
		"event_id":"evt_123",
		"item_id":"item_123",
		"output_index":0,
		"content_index":0,
		"response_id":"resp_123",
		"delta":"hello"
	}`))
	if err != nil {
		t.Fatalf("ToBifrostRealtimeEvent() error = %v", err)
	}
	if event.Delta == nil || event.Delta.Text != "hello" {
		t.Fatalf("Delta = %+v, want text=hello", event.Delta)
	}
}

func TestShouldStartRealtimeTurn(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	tests := []struct {
		name  string
		event *schemas.BifrostRealtimeEvent
		want  bool
	}{
		{
			name:  "response create starts turn",
			event: &schemas.BifrostRealtimeEvent{Type: schemas.RTEventResponseCreate},
			want:  true,
		},
		{
			name:  "audio buffer committed only acknowledges input",
			event: &schemas.BifrostRealtimeEvent{Type: schemas.RTEventInputAudioBufferCommitted},
			want:  false,
		},
		{
			name:  "provider response created starts automatic turn",
			event: &schemas.BifrostRealtimeEvent{Type: schemas.RTEventResponseCreated},
			want:  true,
		},
		{
			name:  "response done does not start turn",
			event: &schemas.BifrostRealtimeEvent{Type: schemas.RTEventResponseDone},
			want:  false,
		},
		{
			name:  "nil event does not start turn",
			event: nil,
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := provider.ShouldStartRealtimeTurn(tt.event); got != tt.want {
				t.Fatalf("ShouldStartRealtimeTurn() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestToProviderRealtimeEventSerializesModernOutputTextDelta(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	outputIndex := 0
	contentIndex := 0
	out, err := provider.ToProviderRealtimeEvent(&schemas.BifrostRealtimeEvent{
		Type: schemas.RealtimeEventType("response.output_text.delta"),
		Delta: &schemas.RealtimeDelta{
			Text:       "hello",
			ItemID:     "item_123",
			OutputIdx:  &outputIndex,
			ContentIdx: &contentIndex,
			ResponseID: "resp_123",
		},
	})
	if err != nil {
		t.Fatalf("ToProviderRealtimeEvent() error = %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if payload["type"] != "response.output_text.delta" {
		t.Fatalf("type = %v, want response.output_text.delta", payload["type"])
	}
	if payload["delta"] != "hello" {
		t.Fatalf("delta = %v, want hello", payload["delta"])
	}
}

func TestToProviderRealtimeEventSerializesSessionID(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	out, err := provider.ToProviderRealtimeEvent(&schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventSessionCreated,
		Session: &schemas.RealtimeSession{
			ID:    "sess_123",
			Model: "gpt-realtime",
		},
	})
	if err != nil {
		t.Fatalf("ToProviderRealtimeEvent() error = %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	session, ok := payload["session"].(map[string]any)
	if !ok {
		t.Fatalf("session = %T, want object", payload["session"])
	}
	if session["id"] != "sess_123" {
		t.Fatalf("session.id = %v, want sess_123", session["id"])
	}
}

func TestToProviderRealtimeEventSerializesMessageItemStatus(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	content := json.RawMessage(`[{"type":"input_audio","transcript":"hello"}]`)
	out, err := provider.ToProviderRealtimeEvent(&schemas.BifrostRealtimeEvent{
		Type: schemas.RealtimeEventType("conversation.item.retrieved"),
		Item: &schemas.RealtimeItem{
			ID:      "item_123",
			Type:    "message",
			Role:    "user",
			Status:  "completed",
			Content: content,
		},
	})
	if err != nil {
		t.Fatalf("ToProviderRealtimeEvent() error = %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	item, ok := payload["item"].(map[string]any)
	if !ok {
		t.Fatalf("item = %T, want object", payload["item"])
	}
	if item["status"] != "completed" {
		t.Fatalf("item.status = %v, want completed", item["status"])
	}
}

func TestToBifrostRealtimeEventPreservesTopLevelResponsePayload(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	event, err := provider.ToBifrostRealtimeEvent(json.RawMessage(`{
		"type":"response.done",
		"event_id":"evt_123",
		"response":{
			"id":"resp_123",
			"output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]
		}
	}`))
	if err != nil {
		t.Fatalf("ToBifrostRealtimeEvent() error = %v", err)
	}

	var response map[string]any
	if err := json.Unmarshal(event.ExtraParams["response"], &response); err != nil {
		t.Fatalf("json.Unmarshal(response) error = %v", err)
	}
	if response["id"] != "resp_123" {
		t.Fatalf("response.id = %v, want resp_123", response["id"])
	}
}

func TestToProviderRealtimeEventSerializesTopLevelResponsePayload(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	out, err := provider.ToProviderRealtimeEvent(&schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventResponseDone,
		ExtraParams: map[string]json.RawMessage{
			"response": json.RawMessage(`{"id":"resp_123","output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]}`),
		},
	})
	if err != nil {
		t.Fatalf("ToProviderRealtimeEvent() error = %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	response, ok := payload["response"].(map[string]any)
	if !ok {
		t.Fatalf("response = %T, want object", payload["response"])
	}
	if response["id"] != "resp_123" {
		t.Fatalf("response.id = %v, want resp_123", response["id"])
	}
}

func TestToBifrostRealtimeEventPreservesTopLevelPartPayload(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	event, err := provider.ToBifrostRealtimeEvent(json.RawMessage(`{
		"type":"response.content_part.added",
		"event_id":"evt_123",
		"item_id":"item_123",
		"output_index":0,
		"content_index":0,
		"part":{
			"type":"text",
			"text":"hello"
		}
	}`))
	if err != nil {
		t.Fatalf("ToBifrostRealtimeEvent() error = %v", err)
	}

	var part map[string]any
	if err := json.Unmarshal(event.ExtraParams["part"], &part); err != nil {
		t.Fatalf("json.Unmarshal(part) error = %v", err)
	}
	if part["type"] != "text" {
		t.Fatalf("part.type = %v, want text", part["type"])
	}
}

func TestToProviderRealtimeEventSerializesTopLevelPartPayload(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	out, err := provider.ToProviderRealtimeEvent(&schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventResponseContentPartAdded,
		ExtraParams: map[string]json.RawMessage{
			"part": json.RawMessage(`{"type":"text","text":"hello"}`),
		},
	})
	if err != nil {
		t.Fatalf("ToProviderRealtimeEvent() error = %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	part, ok := payload["part"].(map[string]any)
	if !ok {
		t.Fatalf("part = %T, want object", payload["part"])
	}
	if part["type"] != "text" {
		t.Fatalf("part.type = %v, want text", part["type"])
	}
}

func TestParseRealtimeEventPreservesNestedSessionExtraParams(t *testing.T) {
	t.Parallel()

	event, err := schemas.ParseRealtimeEvent([]byte(`{
		"type":"session.update",
		"session":{
			"type":"realtime",
			"model":"gpt-4o-realtime-preview",
			"output_modalities":["text"]
		}
	}`))
	if err != nil {
		t.Fatalf("ParseRealtimeEvent() error = %v", err)
	}
	if event.Session == nil {
		t.Fatal("expected session to be parsed")
	}
	var outputModalities []string
	if err := json.Unmarshal(event.Session.ExtraParams["output_modalities"], &outputModalities); err != nil {
		t.Fatalf("json.Unmarshal(output_modalities) error = %v", err)
	}
	if len(outputModalities) != 1 || outputModalities[0] != "text" {
		t.Fatalf("output_modalities = %v, want [text]", outputModalities)
	}
}

func TestToProviderRealtimeEventSerializesNestedSessionExtraParams(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	out, err := provider.ToProviderRealtimeEvent(&schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventSessionUpdate,
		Session: &schemas.RealtimeSession{
			Model: "gpt-4o-realtime-preview",
			ExtraParams: map[string]json.RawMessage{
				"type":              json.RawMessage(`"realtime"`),
				"output_modalities": json.RawMessage(`["text"]`),
			},
		},
	})
	if err != nil {
		t.Fatalf("ToProviderRealtimeEvent() error = %v", err)
	}

	var payload struct {
		Type    string         `json:"type"`
		Session map[string]any `json:"session"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if payload.Type != "session.update" {
		t.Fatalf("type = %q, want %q", payload.Type, "session.update")
	}
	if payload.Session["type"] != "realtime" {
		t.Fatalf("session.type = %v, want realtime", payload.Session["type"])
	}
	outputModalities, ok := payload.Session["output_modalities"].([]any)
	if !ok || len(outputModalities) != 1 || outputModalities[0] != "text" {
		t.Fatalf("session.output_modalities = %v, want [text]", payload.Session["output_modalities"])
	}
}

func TestToProviderRealtimeEventOmitsReadOnlySessionFieldsOnSessionUpdate(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	out, err := provider.ToProviderRealtimeEvent(&schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventSessionUpdate,
		Session: &schemas.RealtimeSession{
			ID:    "sess_123",
			Model: "gpt-realtime",
			ExtraParams: map[string]json.RawMessage{
				"type":          json.RawMessage(`"realtime"`),
				"object":        json.RawMessage(`"realtime.session"`),
				"expires_at":    json.RawMessage(`1774614381`),
				"client_secret": json.RawMessage(`{"value":"secret"}`),
				"modalities":    json.RawMessage(`["text","audio"]`),
			},
		},
	})
	if err != nil {
		t.Fatalf("ToProviderRealtimeEvent() error = %v", err)
	}

	var payload struct {
		Session map[string]any `json:"session"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	for _, key := range []string{"id", "object", "expires_at", "client_secret"} {
		if _, ok := payload.Session[key]; ok {
			t.Fatalf("session.%s unexpectedly present in session.update payload", key)
		}
	}
	if payload.Session["type"] != "realtime" {
		t.Fatalf("session.type = %v, want realtime", payload.Session["type"])
	}
	if payload.Session["model"] != "gpt-realtime" {
		t.Fatalf("session.model = %v, want gpt-realtime", payload.Session["model"])
	}
}

func TestInputAudioBufferAppendRoundtrip(t *testing.T) {
	t.Parallel()

	// Simulate raw audio bytes and base64-encode them as OpenAI expects.
	rawAudio := []byte("fake-pcm-audio-data-bytes")
	b64Audio := base64.StdEncoding.EncodeToString(rawAudio)

	clientEvent := map[string]interface{}{
		"type":  "input_audio_buffer.append",
		"audio": b64Audio,
	}
	clientJSON, err := json.Marshal(clientEvent)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	// Step 1: Parse the client event (same path as wsrealtime.go).
	bifrostEvent, err := schemas.ParseRealtimeEvent(clientJSON)
	if err != nil {
		t.Fatalf("ParseRealtimeEvent() error = %v", err)
	}
	if len(bifrostEvent.Audio) == 0 {
		t.Fatal("bifrostEvent.Audio is empty after ParseRealtimeEvent")
	}

	// Step 2: Convert back to provider format.
	provider := &OpenAIProvider{}
	providerJSON, err := provider.ToProviderRealtimeEvent(bifrostEvent)
	if err != nil {
		t.Fatalf("ToProviderRealtimeEvent() error = %v", err)
	}

	// Step 3: Verify the output JSON contains the audio field with correct value.
	var output map[string]interface{}
	if err := json.Unmarshal(providerJSON, &output); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	audioStr, ok := output["audio"].(string)
	if !ok {
		t.Fatalf("audio field missing or not a string in output: %s", string(providerJSON))
	}
	if audioStr != b64Audio {
		t.Fatalf("audio = %q, want %q", audioStr, b64Audio)
	}
}

func TestRealtimeWebRTCUpstreamErrorCarriesRetryHint(t *testing.T) {
	t.Parallel()

	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusTooManyRequests)
	resp.Header.Set("Retry-After", "7")
	resp.SetBodyString(`{"error":{"message":"slow down"}}`)

	provider := &OpenAIProvider{}
	bifrostErr := provider.realtimeWebRTCUpstreamError(schemas.NewBifrostContext(nil, schemas.NoDeadline), &resp)
	// The upstream status is carried through as ParseOpenAIError read it, so the retry
	// hint sits beside the 429 that gave it meaning rather than a synthetic 502.
	if bifrostErr.StatusCode == nil {
		t.Fatalf("StatusCode = nil, want 429")
	}
	if *bifrostErr.StatusCode != fasthttp.StatusTooManyRequests {
		t.Fatalf("StatusCode = %d, want 429", *bifrostErr.StatusCode)
	}
	if bifrostErr.Error == nil || bifrostErr.Error.Message != "slow down" {
		t.Fatalf("Message = %+v, want upstream message", bifrostErr.Error)
	}
	if bifrostErr.ExtraFields.RetryAfter != 7000 {
		t.Fatalf("RetryAfter = %d, want 7000", bifrostErr.ExtraFields.RetryAfter)
	}
}

// TestRealtimeSessionVoiceKeepsItsForm pins that a voice name goes upstream as a string, as before
// the union type, and a custom voice object as an object.
func TestRealtimeSessionVoiceKeepsItsForm(t *testing.T) {
	t.Parallel()

	provider := &OpenAIProvider{}
	for raw, want := range map[string]string{
		`{"type":"session.update","session":{"voice":"alloy"}}`:            `"voice":"alloy"`,
		`{"type":"session.update","session":{"voice":{"id":"voice_123"}}}`: `"voice":{"id":"voice_123"}`,
	} {
		event, err := schemas.ParseRealtimeEvent([]byte(raw))
		if err != nil {
			t.Fatalf("ParseRealtimeEvent(%s) error = %v", raw, err)
		}
		out, err := provider.ToProviderRealtimeEvent(event)
		if err != nil {
			t.Fatalf("ToProviderRealtimeEvent(%s) error = %v", raw, err)
		}
		if !strings.Contains(string(out), want) {
			t.Fatalf("upstream event = %s, want %s", out, want)
		}
	}

	if got := ExtractNestedVoice(json.RawMessage(`{"output":{"voice":"marin"}}`)); got != "marin" {
		t.Fatalf("ExtractNestedVoice(name) = %q, want marin", got)
	}
	if got := ExtractNestedVoice(json.RawMessage(`{"output":{"voice":{"id":"voice_123"}}}`)); got != "voice_123" {
		t.Fatalf("ExtractNestedVoice(custom) = %q, want voice_123", got)
	}
}

// TestRealtimeWebRTCSDPCarriesForwardedHeaders drives the GA and legacy SDP exchanges against a
// fake upstream that parses the multipart request: the selected client header arrives once with
// the static header it replaces gone, an unlisted one never, and auth and the multipart content
// type stay the provider's.
func TestRealtimeWebRTCSDPCarriesForwardedHeaders(t *testing.T) {
	var mu sync.Mutex
	var seen []*http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil || r.FormValue("sdp") != "offer-sdp" {
			http.Error(w, "bad multipart", http.StatusBadRequest)
			return
		}
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/sdp")
		_, _ = w.Write([]byte("answer-sdp"))
	}))
	defer server.Close()
	provider := NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{
		BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10,
		ExtraHeaders: schemas.NewSecretVarMap(map[string]string{"x-team-id": "static"}),
	}}, testNoopLogger{})
	matcher, err := schemas.NewForwardHeaderMatcher([]string{"x-team-id"}, schemas.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	newCtx := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		c := schemas.NewForwardCandidates(2)
		c.Add("x-team-id", "client")
		c.Add("x-unlisted", "u")
		ctx.SetForwardCandidates(c)
		ctx = ctx.ForDelivery()
		ctx.SelectForwardedHeaders(matcher)
		return ctx
	}
	key := schemas.Key{ID: "k", Value: *schemas.NewSecretVar("sk-test")}
	if answer, bifrostErr := provider.ExchangeRealtimeWebRTCSDP(newCtx(), key, "gpt-realtime", "offer-sdp", nil); bifrostErr != nil || answer != "answer-sdp" {
		t.Fatalf("GA exchange: %q %v", answer, bifrostErr)
	}
	if answer, bifrostErr := provider.ExchangeLegacyRealtimeWebRTCSDP(newCtx(), key, "offer-sdp", nil, "gpt-realtime"); bifrostErr != nil || answer != "answer-sdp" {
		t.Fatalf("legacy exchange: %q %v", answer, bifrostErr)
	}
	// A name the context extra headers hold with no values suppresses the forwarded value.
	suppressed := newCtx()
	suppressed.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"X-Team-Id": {}})
	if answer, bifrostErr := provider.ExchangeRealtimeWebRTCSDP(suppressed, key, "gpt-realtime", "offer-sdp", nil); bifrostErr != nil || answer != "answer-sdp" {
		t.Fatalf("suppressed exchange: %q %v", answer, bifrostErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("upstream saw %d exchanges", len(seen))
	}
	if got := seen[2].Header.Values("X-Team-Id"); len(got) != 1 || got[0] != "static" {
		t.Fatalf("an empty context extra header must suppress the forwarded value, x-team-id %v", got)
	}
	seen = seen[:2]
	for i, r := range seen {
		if got := r.Header.Values("X-Team-Id"); len(got) != 1 || got[0] != "client" {
			t.Fatalf("exchange %d: x-team-id %v", i, got)
		}
		if r.Header.Get("X-Unlisted") != "" || r.Header.Get("Authorization") != "Bearer sk-test" || !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			t.Fatalf("exchange %d headers %v", i, r.Header)
		}
	}
}

// TestRealtimeSetupRequestsNeverForwardWebSocketOrOrigin drives the WebRTC SDP exchange and the
// client secret request with a provider list of sec-* and orig* and a candidate set holding the
// client's WebSocket subprotocol (which can carry its gateway key), its Origin and an ordinary
// Sec-Ch-Ua header: the setup requests carry Sec-Ch-Ua and neither of the others.
func TestRealtimeSetupRequestsNeverForwardWebSocketOrOrigin(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/client_secrets") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":"ek_test","expires_at":1}`))
			return
		}
		w.Header().Set("Content-Type", "application/sdp")
		_, _ = w.Write([]byte("answer-sdp"))
	}))
	defer server.Close()
	provider := NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10}}, testNoopLogger{})
	matcher, err := schemas.NewForwardHeaderMatcher([]string{"sec-*", "orig*"}, schemas.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	newCtx := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		c := schemas.NewForwardCandidates(3)
		c.Add("sec-websocket-protocol", "openai-insecure-api-key.sk-bf-secret")
		c.Add("origin", "https://client.example")
		c.Add("sec-ch-ua", "browser")
		ctx.SetForwardCandidates(c)
		ctx = ctx.ForDelivery()
		ctx.SelectForwardedHeaders(matcher)
		return ctx
	}
	key := schemas.Key{ID: "k", Value: *schemas.NewSecretVar("sk-test")}
	if _, bifrostErr := provider.ExchangeRealtimeWebRTCSDP(newCtx(), key, "gpt-realtime", "offer-sdp", nil); bifrostErr != nil {
		t.Fatalf("SDP exchange: %v", bifrostErr)
	}
	if _, bifrostErr := provider.CreateRealtimeClientSecret(newCtx(), key, json.RawMessage(`{"session":{"type":"realtime","model":"gpt-realtime"}}`)); bifrostErr != nil {
		t.Fatalf("client secret: %v", bifrostErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("upstream saw %d setup requests", len(seen))
	}
	for i, h := range seen {
		if strings.Contains(strings.Join(h.Values("Sec-Websocket-Protocol"), ","), "sk-bf-secret") || h.Get("Origin") != "" {
			t.Errorf("setup request %d carried the client's subprotocol or Origin: %v", i, h)
		}
		if h.Get("Sec-Ch-Ua") != "browser" {
			t.Errorf("setup request %d: an ordinary sec- header still forwards, got %q", i, h.Get("Sec-Ch-Ua"))
		}
	}
}
