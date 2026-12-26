package utils

// Benchmarks for the content-array stream response handler.
//
// Every chat stream chunk whose delta.content is a text/thinking array passes
// through normalizeContentArrayStreamContent before it is decoded, so the
// per-chunk cost of the normalizer (gjson walk over the array, one rebuild of
// the choices array, delta.reasoning synthesis) is on the request path for
// every provider that wires this handler. Track it on its own, separate from
// the SSE framing loop.
//
// Run:
//
//	go test ./core/providers/utils/ -bench BenchmarkContentArrayStreamResponseHandler -benchmem

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

const benchPlainStringChunk = `{"choices":[{"index":0,"delta":{"content":"incrementally streamed token"}}]}`

const benchContentArrayChunk = `{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"Let me think. "}]},{"type":"text","text":"Hello "}]}}]}`

func BenchmarkContentArrayStreamResponseHandler(b *testing.B) {
	b.Run("plain_string_chunk", func(b *testing.B) {
		body := []byte(benchPlainStringChunk)
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		for b.Loop() {
			var response schemas.BifrostChatResponse
			if _, _, err := ContentArrayStreamResponseHandler(body, &response, nil, false, false); err != nil {
				b.Fatalf("plain string chunk: %v", err)
			}
		}
	})

	b.Run("content_array_thinking_and_text", func(b *testing.B) {
		body := []byte(benchContentArrayChunk)
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		for b.Loop() {
			var response schemas.BifrostChatResponse
			if _, _, err := ContentArrayStreamResponseHandler(body, &response, nil, false, false); err != nil {
				b.Fatalf("content array chunk: %v", err)
			}
		}
	})
}
