package openai

import "testing"

// A prompt_progress frame carries NO choices by design — the llama.cpp/vLLM
// convention is an empty choices array beside the top-level prompt_progress
// object. The chat-stream rebuild skips choiceless frames before the delta
// machinery, so without an explicit pass-through the frames die here and a
// client rendering a prefill bar (pi-prefill) never sees them through the
// gateway. Usage-only tails stay skipped: only PromptProgress-bearing frames
// are forwarded.
func TestChatStreamForwardsPromptProgressFrames(t *testing.T) {
	const frame = `{"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",`
	body :=
		`data: ` + frame + `"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n" +
			`data: ` + frame + `"choices":[],"prompt_progress":{"total":100,"cache":20,"processed":60,"time_ms":300}}` + "\n\n" +
			`data: ` + frame + `"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}` + "\n\n" +
			`data: ` + frame + `"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			`data: ` + frame + `"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}` + "\n\n" +
			`data: [DONE]` + "\n\n"

	server := completeSSEServer(t, body)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)

	var roleIdx, progressIdx, contentIdx = -1, -1, -1
	progressCount := 0
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("unexpected stream error at chunk %d: %+v", i, chunk.BifrostError)
		}
		resp := chunk.BifrostChatResponse
		if resp == nil {
			continue
		}
		if resp.PromptProgress != nil {
			progressCount++
			progressIdx = i
			pp := resp.PromptProgress
			if pp.Total == nil || *pp.Total != 100 ||
				pp.Cache == nil || *pp.Cache != 20 ||
				pp.Processed == nil || *pp.Processed != 60 ||
				pp.TimeMs == nil || *pp.TimeMs != 300 {
				t.Errorf("prompt_progress values not preserved verbatim: total=%v cache=%v processed=%v time_ms=%v",
					pp.Total, pp.Cache, pp.Processed, pp.TimeMs)
			}
			if len(resp.Choices) != 0 {
				t.Errorf("progress frame grew choices: %d", len(resp.Choices))
			}
			continue
		}
		// Only progress frames may travel choiceless; a usage-only tail must
		// stay skipped exactly as before.
		if len(resp.Choices) == 0 {
			t.Errorf("chunk %d: choiceless frame leaked through (only prompt_progress frames may)", i)
			continue
		}
		delta := resp.Choices[0].ChatStreamResponseChoice
		if delta != nil && delta.Delta != nil {
			if delta.Delta.Role != nil && roleIdx < 0 {
				roleIdx = i
			}
			if delta.Delta.Content != nil && *delta.Delta.Content == "hi" && contentIdx < 0 {
				contentIdx = i
			}
		}
	}

	if progressCount != 1 {
		t.Fatalf("expected exactly 1 prompt_progress frame through the stream, got %d (chunks: %d)", progressCount, len(chunks))
	}
	if !(roleIdx >= 0 && roleIdx < progressIdx && progressIdx < contentIdx) {
		t.Errorf("progress frame out of order: role=%d progress=%d content=%d", roleIdx, progressIdx, contentIdx)
	}
	if contentIdx < 0 {
		t.Errorf("the content frame after the progress frame never arrived")
	}
}

// A progress-first stream used to lose its first content delta from the
// accumulated and logged answer: the forwarding bypass skipped the emission
// bookkeeping, so the progress frame went out with no ChunkIndex assigned and
// the next content frame then reused index 0. Regular bookkeeping applies -
// progress frames consume an index like any other emitted frame, keeping
// indexes unique and increasing across the stream.
func TestChatStreamProgressFramesConsumeUniqueChunkIndexes(t *testing.T) {
	const frame = `{"id":"chatcmpl-idx","object":"chat.completion.chunk","created":1,"model":"repro-model",`
	body :=
		`data: ` + frame + `"choices":[],"prompt_progress":{"total":50,"cache":0,"processed":10,"time_ms":100}}` + "\n\n" +
			`data: ` + frame + `"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}` + "\n\n" +
			`data: ` + frame + `"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			`data: [DONE]` + "\n\n"

	server := completeSSEServer(t, body)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)

	progressIdxSeen, contentIdxSeen := -1, -1
	for _, chunk := range chunks {
		resp := chunk.BifrostChatResponse
		if resp == nil {
			continue
		}
		if resp.PromptProgress != nil && progressIdxSeen < 0 {
			progressIdxSeen = resp.ExtraFields.ChunkIndex
		}
		if len(resp.Choices) > 0 {
			delta := resp.Choices[0].ChatStreamResponseChoice
			if delta != nil && delta.Delta != nil && delta.Delta.Content != nil &&
				*delta.Delta.Content == "hello" && contentIdxSeen < 0 {
				contentIdxSeen = resp.ExtraFields.ChunkIndex
			}
		}
	}
	if progressIdxSeen < 0 || contentIdxSeen < 0 {
		t.Fatalf("expected a progress frame and the content delta, got progress=%d content=%d", progressIdxSeen, contentIdxSeen)
	}
	if contentIdxSeen <= progressIdxSeen {
		t.Errorf("chunk indexes not unique/increasing: progress=%d content=%d (a progress-first stream must not reuse index 0 for the first content delta)", progressIdxSeen, contentIdxSeen)
	}
}
