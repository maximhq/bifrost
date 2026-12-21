package openai

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestNewOpenAIProviderUsesLargeResponseHeaderBuffer(t *testing.T) {
	provider := NewOpenAIProvider(&schemas.ProviderConfig{}, testNoopLogger{})
	if provider.client.ReadBufferSize < 32*1024 {
		t.Fatalf("ReadBufferSize = %d, want at least %d", provider.client.ReadBufferSize, 32*1024)
	}
	if provider.streamingClient.ReadBufferSize < 32*1024 {
		t.Fatalf("streaming ReadBufferSize = %d, want at least %d", provider.streamingClient.ReadBufferSize, 32*1024)
	}
}
