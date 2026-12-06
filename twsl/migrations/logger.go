package migrations

import "github.com/maximhq/bifrost/core/schemas"

// noopLogger keeps edition migrations usable before the transport logger is
// set; production boot passes the real schemas.Logger from main.
type noopLogger struct{}

func (noopLogger) Debug(string, ...any)                   {}
func (noopLogger) Info(string, ...any)                    {}
func (noopLogger) Warn(string, ...any)                    {}
func (noopLogger) Error(string, ...any)                   {}
func (noopLogger) Fatal(string, ...any)                   {}
func (noopLogger) SetLevel(schemas.LogLevel)              {}
func (noopLogger) SetOutputType(schemas.LoggerOutputType) {}

func (noopLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return noopBuilder{}
}

type noopBuilder struct{}

func (noopBuilder) Str(string, string) schemas.LogEventBuilder  { return noopBuilder{} }
func (noopBuilder) Int(string, int) schemas.LogEventBuilder     { return noopBuilder{} }
func (noopBuilder) Int64(string, int64) schemas.LogEventBuilder { return noopBuilder{} }
func (noopBuilder) Send()                                       {}

// NoopLogger returns a discard logger usable by edition migrations and factories.
func NoopLogger() schemas.Logger { return noopLogger{} }
