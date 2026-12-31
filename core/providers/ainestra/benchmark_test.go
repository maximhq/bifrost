package ainestra

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/providers/openai"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

// Run with:
//
//	go test ./providers/ainestra/ -run '^$' -bench . -benchmem

// BenchmarkAinestraToOpenAIChatRequest measures the delegated chat request conversion
// cost for Ainestra Cloud against a peer OpenAI-compatible provider.
func BenchmarkAinestraToOpenAIChatRequest(b *testing.B) {
	for _, provider := range []schemas.ModelProvider{schemas.Nebius, schemas.Ainestra} {
		b.Run(string(provider), func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: provider,
				Model:    "deepseek-v4-pro",
				Input: []schemas.ChatMessage{
					{
						Role:    schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Reply with PONG.")},
					},
				},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: schemas.Ptr(256),
				},
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = openai.ToOpenAIChatRequest(ctx, req)
			}
		})
	}
}

// BenchmarkNormalizeBaseURL measures base URL normalization on initialization.
func BenchmarkNormalizeBaseURL(b *testing.B) {
	for _, raw := range []string{"", "https://api.ainestracloud.com/v1/"} {
		name := raw
		if name == "" {
			name = "default"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = normalizeBaseURL(raw)
			}
		})
	}
}
