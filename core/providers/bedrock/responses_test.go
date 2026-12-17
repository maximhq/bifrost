package bedrock_test

import (
	"context"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	"github.com/maximhq/bifrost/core/schemas"
	"testing"
)

func TestNativeClaudeCodeThinkingDisplay(t *testing.T) {
	for _, display := range []string{"", "omitted", "summarized"} {
		t.Run(display, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyUserAgent, "claude-cli/2.1.0 (external, cli)")
			in := &anthropic.AnthropicMessageRequest{Model: "bedrock/us.anthropic.claude-opus-4-7", MaxTokens: 4096, Thinking: &anthropic.AnthropicThinking{Type: "adaptive"}}
			if display != "" {
				in.Thinking.Display = schemas.Ptr(display)
			}
			neutral := in.ToBifrostResponsesRequest(ctx)
			if neutral.Params.Reasoning.Summary == nil {
				t.Fatal("Claude Code summary was not derived")
			}
			out, err := bedrock.ToBedrockResponsesRequest(ctx, neutral)
			if err != nil {
				t.Fatal(err)
			}
			raw, ok := out.AdditionalModelRequestFields.Get("thinking")
			if !ok {
				t.Fatal("missing thinking")
			}
			thinking := raw.(map[string]any)
			got, exists := thinking["display"]
			if display == "" && exists {
				t.Fatalf("unexpected display: %v", got)
			}
			if display != "" && got != display {
				t.Fatalf("display = %v, want %s", got, display)
			}
		})
	}
}
