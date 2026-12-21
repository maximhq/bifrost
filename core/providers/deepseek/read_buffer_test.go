package deepseek

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

type readBufferTestLogger struct{}

func (readBufferTestLogger) Debug(string, ...any)                   {}
func (readBufferTestLogger) Info(string, ...any)                    {}
func (readBufferTestLogger) Warn(string, ...any)                    {}
func (readBufferTestLogger) Error(string, ...any)                   {}
func (readBufferTestLogger) Fatal(string, ...any)                   {}
func (readBufferTestLogger) SetLevel(schemas.LogLevel)              {}
func (readBufferTestLogger) SetOutputType(schemas.LoggerOutputType) {}
func (readBufferTestLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

func TestNewDeepSeekProviderUsesLargeResponseHeaderBuffer(t *testing.T) {
	provider, err := NewDeepSeekProvider(&schemas.ProviderConfig{}, readBufferTestLogger{})
	if err != nil {
		t.Fatalf("NewDeepSeekProvider() error = %v", err)
	}
	if provider.client.ReadBufferSize < 32*1024 {
		t.Fatalf("ReadBufferSize = %d, want at least %d", provider.client.ReadBufferSize, 32*1024)
	}
	if provider.streamingClient.ReadBufferSize < 32*1024 {
		t.Fatalf("streaming ReadBufferSize = %d, want at least %d", provider.streamingClient.ReadBufferSize, 32*1024)
	}
}
