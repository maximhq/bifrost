package openai

import (
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// An SSE chunk that does not decode is a lost part of the answer: skipping it and
// completing the stream hands the caller a shorter answer, or a missing tool call,
// with no sign anything went wrong. The stream must end with an error at that chunk.
// See https://github.com/maximhq/bifrost/issues/8418.

// undecodableLine is a data line whose JSON is cut mid-value, as an upstream body
// that ends mid-line, or a proxy that drops bytes, produces.
const undecodableLine = `data: {"id":"cut","choices":[{"index":0,"delta":{"content":"lo wor` + "\n\n"

// assertEndsWithUndecodableChunkError checks that only the last chunk is an error,
// with the retryable upstream-connection shape of the truncation error, so a stream
// that fails before forwarding anything can still be retried or fall back.
func assertEndsWithUndecodableChunkError(t *testing.T, chunks []*schemas.BifrostStreamChunk) {
	t.Helper()
	if len(chunks) == 0 {
		t.Fatal("expected the stream to end with an error chunk, got no chunks")
	}
	for i, chunk := range chunks[:len(chunks)-1] {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d: unexpected error before the last chunk: %+v", i, chunk.BifrostError)
		}
	}
	err := chunks[len(chunks)-1].BifrostError
	if err == nil {
		t.Fatalf("expected the stream to end with an error, the last chunk was %+v", chunks[len(chunks)-1])
	}
	if err.IsBifrostError {
		t.Error("the error must have IsBifrostError=false so the retry loop does not break early")
	}
	if err.StatusCode == nil || *err.StatusCode != 502 {
		t.Errorf("expected StatusCode 502, got %v", err.StatusCode)
	}
	if err.Error == nil || err.Error.Message != schemas.ErrProviderStreamChunkUndecodable {
		t.Errorf("expected message %q, got %+v", schemas.ErrProviderStreamChunkUndecodable, err.Error)
	}
	if err.Error != nil && (err.Error.Type == nil || *err.Error.Type != schemas.ProviderConnectionFailed) {
		t.Errorf("expected error type %q, got %v", schemas.ProviderConnectionFailed, err.Error.Type)
	}
}

func TestChatStreamUndecodableChunkEndsTheStream(t *testing.T) {
	stop := "stop"
	server := completeSSEServer(t, chatChunk("Hel", nil)+undecodableLine+
		chatChunk("ld", nil)+chatChunk("", &stop)+"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	assertEndsWithUndecodableChunkError(t, chunks)
	if len(chunks) != 2 || chunks[0].BifrostChatResponse == nil {
		t.Fatalf("expected the content before the bad chunk plus one error chunk, got %d: %+v", len(chunks), chunks)
	}
}

// Nothing was forwarded yet, so the error is the first chunk, which lets the
// request be retried or fall back like a stream truncated before its first byte.
func TestChatStreamUndecodableFirstChunkIsTheOnlyChunk(t *testing.T) {
	stop := "stop"
	server := completeSSEServer(t, undecodableLine+chatChunk("ld", nil)+chatChunk("", &stop)+"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	assertEndsWithUndecodableChunkError(t, chunks)
	if len(chunks) != 1 {
		t.Fatalf("expected only the error chunk, got %d: %+v", len(chunks), chunks)
	}
}

func TestTextCompletionStreamUndecodableChunkEndsTheStream(t *testing.T) {
	textChunk := func(text, finish string) string {
		return `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"` +
			text + `","finish_reason":` + finish + `}]}` + "\n\n"
	}
	server := completeSSEServer(t, textChunk("Hel", "null")+undecodableLine+
		textChunk("ld", "null")+textChunk("", `"stop"`)+"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	assertEndsWithUndecodableChunkError(t, collectChunks(t, stream))
}

func TestResponsesStreamUndecodableChunkEndsTheStream(t *testing.T) {
	delta := func(sequence, text string) string {
		return "event: response.output_text.delta\n" +
			`data: {"type":"response.output_text.delta","sequence_number":` + sequence + `,"delta":"` + text + `"}` + "\n\n"
	}
	server := completeSSEServer(t, delta("1", "Hel")+undecodableLine+delta("2", "ld")+
		"event: response.completed\n"+
		`data: {"type":"response.completed","sequence_number":3,"response":{"id":"resp-repro","object":"response","status":"completed","output":[]}}`+"\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
	stream, bifrostErr := provider.ResponsesStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	assertEndsWithUndecodableChunkError(t, collectChunks(t, stream))
}

func TestSpeechStreamUndecodableChunkEndsTheStream(t *testing.T) {
	server := completeSSEServer(t, `data: {"type":"speech.audio.delta","audio":"aGk="}`+"\n\n"+undecodableLine+
		`data: {"type":"speech.audio.delta","audio":"aGk="}`+"\n\n"+
		`data: {"type":"speech.audio.done","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`+"\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostSpeechRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o-mini-tts",
		Input:    &schemas.SpeechInput{Input: "hello"},
		Params:   &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: schemas.Ptr("alloy")}},
	}
	stream, bifrostErr := provider.SpeechStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	assertEndsWithUndecodableChunkError(t, collectChunks(t, stream))
}

func TestTranscriptionStreamUndecodableChunkEndsTheStream(t *testing.T) {
	server := completeSSEServer(t, `data: {"type":"transcript.text.delta","delta":"Hel"}`+"\n\n"+undecodableLine+
		`data: {"type":"transcript.text.delta","delta":"ld"}`+"\n\n"+
		`data: {"type":"transcript.text.done","text":"Helld"}`+"\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTranscriptionRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o-transcribe",
		Input:    &schemas.TranscriptionInput{File: []byte("fake-audio"), Filename: "audio.wav"},
	}
	stream, bifrostErr := provider.TranscriptionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	assertEndsWithUndecodableChunkError(t, chunks)
	for _, chunk := range chunks {
		if r := chunk.BifrostTranscriptionStreamResponse; r != nil && r.Delta != nil && strings.Contains(*r.Delta, "ld") {
			t.Fatalf("the text after the bad chunk must not be forwarded, got %+v", r)
		}
	}
}

func TestImageGenerationStreamUndecodableChunkEndsTheStream(t *testing.T) {
	server := completeSSEServer(t, "data: "+openAIPartialImageEvent+"\n\n"+undecodableLine+
		`data: {"type":"image_generation.completed","b64_json":"aGk=","sequence_number":2}`+"\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostImageGenerationRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.ImageGenerationInput{Prompt: "a cat"},
	}
	stream, bifrostErr := provider.ImageGenerationStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	assertEndsWithUndecodableChunkError(t, collectChunks(t, stream))
}

func TestImageEditStreamUndecodableChunkEndsTheStream(t *testing.T) {
	server := completeSSEServer(t, "data: "+openAIPartialImageEditEvent+"\n\n"+undecodableLine+
		`data: {"type":"image_edit.completed","b64_json":"aGk=","sequence_number":2}`+"\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostImageEditRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: &schemas.ImageEditInput{
			Prompt: "make it blue",
			Images: []schemas.ImageInput{{Image: []byte("fake-png-bytes")}},
		},
	}
	stream, bifrostErr := provider.ImageEditStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	assertEndsWithUndecodableChunkError(t, collectChunks(t, stream))
}
