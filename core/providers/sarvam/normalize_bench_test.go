package sarvam

import (
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

var benchmarkNormalizedRequest *schemas.BifrostChatRequest

func BenchmarkNormalizeRequest(b *testing.B) {
	for _, tc := range []struct {
		name               string
		count, bytes       int
		developer, flatten bool
	}{
		{"noop_10", 10, 16, false, false},
		{"noop_1000", 1000, 16, false, false},
		{"flatten_10_1KiB", 10, 1024, false, true},
		{"developer_10", 10, 16, true, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			value := strings.Repeat("x", tc.bytes)
			req := &schemas.BifrostChatRequest{Input: make([]schemas.ChatMessage, tc.count)}
			for i := range req.Input {
				req.Input[i] = schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &value}}
				if tc.flatten {
					req.Input[i].Content = &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeText, Text: &value}}}
				}
			}
			if tc.developer {
				req.Input[0].Role = schemas.ChatMessageRoleDeveloper
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				benchmarkNormalizedRequest = normalizeRequest(req)
			}
		})
	}
}
