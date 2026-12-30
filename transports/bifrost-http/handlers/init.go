package handlers

import (
	"sync/atomic"

	"github.com/maximhq/bifrost/core/schemas"
)

var version string

// logger is assigned once and never reassigned: SetLogger swaps the logger it forwards to. Handler
// goroutines (heartbeats, realtime sessions) read logger without a lock, so a reassigned variable
// would race with every later SetLogger call, which tests make many times in one process.
var logger schemas.Logger = &forwardingLogger{}

// forwardingLogger sends every call to the logger SetLogger last installed, and drops them while
// none is installed.
type forwardingLogger struct {
	target atomic.Pointer[schemas.Logger]
}

func (f *forwardingLogger) current() schemas.Logger {
	if l := f.target.Load(); l != nil {
		return *l
	}
	return nil
}

func (f *forwardingLogger) Debug(msg string, args ...any) {
	if l := f.current(); l != nil {
		l.Debug(msg, args...)
	}
}

func (f *forwardingLogger) Info(msg string, args ...any) {
	if l := f.current(); l != nil {
		l.Info(msg, args...)
	}
}

func (f *forwardingLogger) Warn(msg string, args ...any) {
	if l := f.current(); l != nil {
		l.Warn(msg, args...)
	}
}

func (f *forwardingLogger) Error(msg string, args ...any) {
	if l := f.current(); l != nil {
		l.Error(msg, args...)
	}
}

func (f *forwardingLogger) Fatal(msg string, args ...any) {
	if l := f.current(); l != nil {
		l.Fatal(msg, args...)
	}
}

func (f *forwardingLogger) SetLevel(level schemas.LogLevel) {
	if l := f.current(); l != nil {
		l.SetLevel(level)
	}
}

func (f *forwardingLogger) SetOutputType(outputType schemas.LoggerOutputType) {
	if l := f.current(); l != nil {
		l.SetOutputType(outputType)
	}
}

func (f *forwardingLogger) LogHTTPRequest(level schemas.LogLevel, msg string) schemas.LogEventBuilder {
	if l := f.current(); l != nil {
		return l.LogHTTPRequest(level, msg)
	}
	return noopLogEvent{}
}

// noopLogEvent is the structured log entry handed out while no logger is installed.
type noopLogEvent struct{}

func (noopLogEvent) Str(string, string) schemas.LogEventBuilder  { return noopLogEvent{} }
func (noopLogEvent) Int(string, int) schemas.LogEventBuilder     { return noopLogEvent{} }
func (noopLogEvent) Int64(string, int64) schemas.LogEventBuilder { return noopLogEvent{} }
func (noopLogEvent) Send()                                       {}

// SetLogger sets the logger for the application.
func SetLogger(l schemas.Logger) {
	if l == nil {
		logger.(*forwardingLogger).target.Store(nil)
		return
	}
	logger.(*forwardingLogger).target.Store(&l)
}

// SetVersion sets the version for the application.
func SetVersion(v string) {
	version = v
}

func GetVersion() string {
	return version
}
