package gnani

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func BenchmarkDecodeEvonChat(b *testing.B) {
	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"Pune [1]","web_search":{"sources":[{"id":1,"url":"https://example.org","title":"Pune"}]}}}]}`)
	b.ReportAllocs()
	for b.Loop() {
		var response schemas.BifrostChatResponse
		if _, _, err := decodeChatResponse(body, &response, nil, false, false); err != nil {
			b.Fatal(err)
		}
	}
}
