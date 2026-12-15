package azure

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// A prompt_progress frame is live prefill telemetry, not startup metadata.
// Withholding it collapses an entire prefill into one burst when the first
// content token commits the stream (headers included); it must commit like
// real output. Every other classification this predicate makes is unchanged.
func TestIsAzureChatStreamPreamblePromptProgressCommits(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	progress := &schemas.BifrostChatPromptProgress{
		Total: i64(100), Cache: i64(20), Processed: i64(60), TimeMs: i64(300),
	}

	t.Run("progress frame is not preamble", func(t *testing.T) {
		resp := &schemas.BifrostChatResponse{
			Choices:        []schemas.BifrostResponseChoice{},
			PromptProgress: progress,
		}
		if isAzureChatStreamPreamble(resp) {
			t.Error("prompt_progress frame classified as startup metadata — it would be withheld until the first content token")
		}
		chunk := &schemas.BifrostStreamChunk{BifrostChatResponse: resp}
		if IsStreamPreamble(chunk) {
			t.Error("IsStreamPreamble held a prompt_progress frame")
		}
	})

	t.Run("same frame without the field stays withheld", func(t *testing.T) {
		resp := &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{}}
		if !isAzureChatStreamPreamble(resp) {
			t.Error("choiceless non-progress frame stopped being startup metadata")
		}
	})

	t.Run("usage-only frame still commits", func(t *testing.T) {
		resp := &schemas.BifrostChatResponse{Usage: &schemas.BifrostLLMUsage{}}
		if isAzureChatStreamPreamble(resp) {
			t.Error("usage frame classified as preamble")
		}
	})
}
