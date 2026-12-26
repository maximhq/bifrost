package vllm

import (
	"context"
	"strings"
	"testing"
	"time"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

// Events captured from vLLM's transcription stream format: audio longer than
// the model's clip length is split into chunks, and the last delta of each
// chunk carries finish_reason "stop".
const (
	vllmTranscriptionDeltaOne  = `data: {"object":"transcription.chunk","choices":[{"delta":{"content":"first"}}]}` + "\n\n"
	vllmTranscriptionStopOne   = `data: {"object":"transcription.chunk","choices":[{"delta":{"content":" chunk."},"finish_reason":"stop","stop_reason":null}]}` + "\n\n"
	vllmTranscriptionDeltaTwo  = `data: {"object":"transcription.chunk","choices":[{"delta":{"content":" Second"}}]}` + "\n\n"
	vllmTranscriptionStopTwo   = `data: {"object":"transcription.chunk","choices":[{"delta":{"content":" chunk."},"finish_reason":"stop","stop_reason":null}]}` + "\n\n"
	vllmTranscriptionUsage     = `data: {"object":"transcription.chunk","choices":[],"usage":{"prompt_tokens":10,"total_tokens":14,"completion_tokens":4}}` + "\n\n"
	vllmTranscriptionDone      = "data: [DONE]\n\n"
	vllmTranscriptionFullText  = "first chunk. Second chunk."
	vllmTranscriptionDrainTime = 5 * time.Second
)

func streamVLLMTranscription(t *testing.T, events ...string) []*schemas.BifrostStreamChunk {
	t.Helper()

	server := sseServer(events...)
	defer server.Close()

	provider := newTestVLLMResponsesStreamProvider(t, false, false)
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	postHookRunner := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}
	request := &schemas.BifrostTranscriptionRequest{
		Provider: schemas.VLLM,
		Model:    "whisper-large-v3",
		Input:    &schemas.TranscriptionInput{File: []byte("audio"), Filename: "audio.mp3"},
	}

	stream, bifrostErr := provider.TranscriptionStream(ctx, postHookRunner, nil, testVLLMKey(server.URL), request)
	if bifrostErr != nil {
		t.Fatalf("TranscriptionStream returned an error: %+v", bifrostErr)
	}
	return drainStreamWithTimeout(t, stream, vllmTranscriptionDrainTime)
}

func TestTranscriptionStream_StopOfEachAudioChunkDoesNotEndStream(t *testing.T) {
	tests := []struct {
		name      string
		terminal  []string
		wantUsage bool
	}{
		{name: "usage event then done marker", terminal: []string{vllmTranscriptionUsage, vllmTranscriptionDone}, wantUsage: true},
		{name: "done marker only", terminal: []string{vllmTranscriptionDone}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			events := append([]string{
				vllmTranscriptionDeltaOne, vllmTranscriptionStopOne,
				vllmTranscriptionDeltaTwo, vllmTranscriptionStopTwo,
			}, tt.terminal...)
			chunks := streamVLLMTranscription(t, events...)

			var deltas strings.Builder
			var terminals []*schemas.BifrostTranscriptionStreamResponse
			for i, chunk := range chunks {
				if chunk.BifrostError != nil {
					t.Fatalf("chunk %d is an error: %+v", i, chunk.BifrostError)
				}
				response := chunk.BifrostTranscriptionStreamResponse
				if response == nil {
					t.Fatalf("chunk %d has no transcription response", i)
				}
				if response.ExtraFields.ChunkIndex != i {
					t.Errorf("chunk %d has index %d", i, response.ExtraFields.ChunkIndex)
				}
				if response.Type == schemas.TranscriptionStreamResponseTypeDone {
					terminals = append(terminals, response)
					continue
				}
				if response.Delta != nil {
					deltas.WriteString(*response.Delta)
				}
			}

			if deltas.String() != vllmTranscriptionFullText {
				t.Errorf("deltas = %q, want %q", deltas.String(), vllmTranscriptionFullText)
			}
			if len(terminals) != 1 {
				t.Fatalf("got %d done events, want 1", len(terminals))
			}
			if last := chunks[len(chunks)-1].BifrostTranscriptionStreamResponse; last != terminals[0] {
				t.Errorf("the done event is not the last chunk")
			}
			if terminals[0].Text != vllmTranscriptionFullText {
				t.Errorf("done text = %q, want %q", terminals[0].Text, vllmTranscriptionFullText)
			}
			if hasUsage := terminals[0].Usage != nil; hasUsage != tt.wantUsage {
				t.Errorf("done event has usage = %v, want %v", hasUsage, tt.wantUsage)
			}
		})
	}
}

// A body that closes after a stop, without the usage event or [DONE], may have
// lost the remaining audio chunks, so it must not look like a full transcript.
func TestTranscriptionStream_EOFAfterStopReportsTruncation(t *testing.T) {
	chunks := streamVLLMTranscription(t, vllmTranscriptionDeltaOne, vllmTranscriptionStopOne)

	if len(chunks) == 0 {
		t.Fatal("got no chunks")
	}
	for i, chunk := range chunks {
		if response := chunk.BifrostTranscriptionStreamResponse; response != nil && response.Type == schemas.TranscriptionStreamResponseTypeDone {
			t.Errorf("chunk %d is a done event", i)
		}
	}
	if chunks[len(chunks)-1].BifrostError == nil {
		t.Error("the last chunk is not an error")
	}
}

func BenchmarkParseVLLMTranscriptionStreamChunk(b *testing.B) {
	chunks := []struct{ name, event string }{
		{name: "delta", event: vllmTranscriptionDeltaOne},
		{name: "stop", event: vllmTranscriptionStopOne},
		{name: "usage", event: vllmTranscriptionUsage},
	}
	for _, chunk := range chunks {
		data := []byte(strings.TrimSpace(strings.TrimPrefix(chunk.event, "data: ")))
		b.Run(chunk.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, ok := parseVLLMTranscriptionStreamChunk(data); !ok {
					b.Fatal("chunk was not parsed")
				}
			}
		})
	}
}
