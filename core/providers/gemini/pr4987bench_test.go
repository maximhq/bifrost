package gemini

import (
	"github.com/maximhq/bifrost/core/schemas"
	"strings"
	"testing"
)

func BenchmarkPR4987(b *testing.B) {
	for _, kind := range []string{"none", "other", "newkeys"} {
		b.Run(kind, func(b *testing.B) {
			var extra map[string]interface{}
			switch kind {
			case "other":
				extra = map[string]interface{}{"cached_content": "cached"}
			case "newkeys":
				extra = map[string]interface{}{"translation_config": map[string]interface{}{"targetLanguageCode": "fr"}, "enable_enhanced_civic_answers": true, "response_format": map[string]interface{}{"text": map[string]interface{}{"mimeType": "text/plain"}}}
			}
			content := strings.Repeat("x", 1024)
			chat := &schemas.BifrostChatRequest{Model: "gemini-2.5-flash", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &content}}}, Params: &schemas.ChatParameters{ExtraParams: extra}}
			responses := &schemas.BifrostResponsesRequest{Model: "gemini-2.5-flash", Input: []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: &content}}}, Params: &schemas.ResponsesParameters{ExtraParams: extra}}
			b.Run("chat", func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					if _, err := ToGeminiChatCompletionRequest(nil, chat); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("responses", func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					if _, err := ToGeminiResponsesRequest(nil, responses); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
