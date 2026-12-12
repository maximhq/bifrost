package logging

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

func errorWithRawPayloads() *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: false,
		Error:          &schemas.ErrorField{Message: "provider rejected request"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RawRequest:  map[string]any{"messages": "RAW_REQUEST_MARKER"},
			RawResponse: map[string]any{"body": "RAW_RESPONSE_MARKER"},
		},
	}
}

// Regression test: logstore's SerializeFields serializes ErrorDetailsParsed
// into ErrorDetails on write. If the parsed field holds the unsanitized error,
// raw request/response payloads reach the store even when content logging is
// disabled.
func TestSanitizedErrorDetailsSurviveSerializeFields(t *testing.T) {
	entry := &logstore.Log{ID: "req-1"}
	entry.ErrorDetailsParsed = sanitizeErrorForLogging(errorWithRawPayloads(), false, false)

	if entry.ErrorDetailsParsed == nil {
		t.Fatal("ErrorDetailsParsed should be set")
	}
	if entry.ErrorDetailsParsed.ExtraFields.RawRequest != nil ||
		entry.ErrorDetailsParsed.ExtraFields.RawResponse != nil {
		t.Error("ErrorDetailsParsed should not retain raw payloads when content logging is disabled")
	}

	// Simulate the DB write path (BeforeCreate calls SerializeFields).
	if err := entry.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() error: %v", err)
	}
	if strings.Contains(entry.ErrorDetails, "RAW_REQUEST_MARKER") ||
		strings.Contains(entry.ErrorDetails, "RAW_RESPONSE_MARKER") {
		t.Error("serialized ErrorDetails must not contain raw payloads when content logging is disabled")
	}
	if !strings.Contains(entry.ErrorDetails, "provider rejected request") {
		t.Error("serialized ErrorDetails should still contain the error message")
	}
}

// When content logging and raw storage are both enabled, raw payloads are
// intentionally preserved.
func TestRawErrorDetailsPreservedWhenEnabled(t *testing.T) {
	entry := &logstore.Log{ID: "req-2"}
	entry.ErrorDetailsParsed = sanitizeErrorForLogging(errorWithRawPayloads(), true, true)

	if entry.ErrorDetailsParsed == nil {
		t.Fatal("ErrorDetailsParsed should be set")
	}
	if entry.ErrorDetailsParsed.ExtraFields.RawRequest == nil {
		t.Error("raw payloads should be preserved when content logging and raw storage are enabled")
	}
	if err := entry.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() error: %v", err)
	}
	if !strings.Contains(entry.ErrorDetails, "RAW_REQUEST_MARKER") {
		t.Error("serialized ErrorDetails should contain raw payloads when explicitly enabled")
	}
}

func TestTimeoutErrorDetailsSuppressRawCauseOrPayloadsWithoutOptIn(t *testing.T) {
	err := errorWithRawPayloads()
	err.Error.Error = errors.New("dial tcp secret.internal: timeout")
	err.ExtraFields.TimeoutSource = schemas.TimeoutSourceUpstreamConnection
	err.ExtraFields.ConfiguredTimeoutSeconds = 600
	err.ExtraFields.ElapsedMS = 27_000
	err.ExtraFields.UpstreamResponseReceived = schemas.Ptr(false)

	sanitized := sanitizeErrorForLogging(err, false, false)
	if sanitized.Error.Error != nil || sanitized.ExtraFields.RawRequest != nil || sanitized.ExtraFields.RawResponse != nil {
		t.Fatal("timeout request records must not retain raw cause or payloads")
	}
	if sanitized.ExtraFields.TimeoutSource != schemas.TimeoutSourceUpstreamConnection || sanitized.ExtraFields.ElapsedMS != 27_000 {
		t.Fatal("safe structured timeout metadata must be preserved")
	}
	if err.Error.Error == nil || err.ExtraFields.RawRequest == nil {
		t.Fatal("sanitizer must not mutate the original error")
	}
}

func TestTimeoutErrorDetailsSuppressUpstreamMessageWithoutOptIn(t *testing.T) {
	err := errorWithRawPayloads()
	err.Error.Message = "gateway timeout contacting https://user:secret@proxy.internal?X-Amz-Signature=top-secret"
	err.ExtraFields.TimeoutSource = schemas.TimeoutSourceUpstreamHTTP504

	sanitized := sanitizeErrorForLogging(err, false, false)
	if sanitized.Error.Message != "upstream returned HTTP 504 Gateway Timeout" {
		t.Fatalf("expected canonical timeout message, got %q", sanitized.Error.Message)
	}
	if err.Error.Message == sanitized.Error.Message {
		t.Fatal("sanitizer must not mutate the original error")
	}
}

func TestTimeoutErrorDetailsKeepParsedHTTP504WithContentLogging(t *testing.T) {
	err := errorWithRawPayloads()
	err.ExtraFields.TimeoutSource = schemas.TimeoutSourceUpstreamHTTP504
	err.Error.Message = "generation timed out; reduce max_tokens"
	err.Error.Error = errors.New("upstream internal diagnostic")
	err.Error.Param = "raw parameter"

	sanitized := sanitizeErrorForLogging(err, true, false)
	if sanitized.Error.Message != err.Error.Message {
		t.Fatalf("parsed provider message was changed to %q", sanitized.Error.Message)
	}
	if sanitized.ExtraFields.RawRequest != nil || sanitized.ExtraFields.RawResponse != nil ||
		sanitized.Error.Error != nil || sanitized.Error.Param != nil {
		t.Fatal("raw diagnostics must be omitted when raw storage is disabled")
	}
}

func TestTimeoutErrorDetailsHonorRawStorageOptIn(t *testing.T) {
	err := errorWithRawPayloads()
	err.Error.Error = errors.New("upstream timeout while generating model output")
	err.ExtraFields.TimeoutSource = schemas.TimeoutSourceUpstreamHTTP504
	if got := sanitizeErrorForLogging(err, true, true); got != err {
		t.Fatalf("enabled content and raw logging should preserve the original error: %#v", got)
	}
}

func TestSanitizeErrorForLoggingNilError(t *testing.T) {
	entry := &logstore.Log{ID: "req-3"}
	entry.ErrorDetailsParsed = sanitizeErrorForLogging(nil, false, false)
	if entry.ErrorDetailsParsed != nil {
		t.Error("nil error should leave ErrorDetailsParsed nil")
	}
	if err := entry.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() error: %v", err)
	}
	if entry.ErrorDetails != "" {
		t.Error("nil error should leave ErrorDetails empty")
	}
}

// MCPToolLog counterpart: same sanitization semantics through its own
// SerializeFields.
func TestSanitizedMCPErrorDetailsSurviveSerializeFields(t *testing.T) {
	entry := &logstore.MCPToolLog{ID: "mcp-1"}
	entry.ErrorDetailsParsed = sanitizeErrorForLogging(errorWithRawPayloads(), false, false)

	if entry.ErrorDetailsParsed == nil {
		t.Fatal("ErrorDetailsParsed should be set")
	}
	if entry.ErrorDetailsParsed.ExtraFields.RawRequest != nil ||
		entry.ErrorDetailsParsed.ExtraFields.RawResponse != nil {
		t.Error("ErrorDetailsParsed should not retain raw payloads when content logging is disabled")
	}
	if err := entry.SerializeFields(); err != nil {
		t.Fatalf("SerializeFields() error: %v", err)
	}
	if strings.Contains(entry.ErrorDetails, "RAW_REQUEST_MARKER") {
		t.Error("serialized ErrorDetails must not contain raw payloads when content logging is disabled")
	}
	if !strings.Contains(entry.ErrorDetails, "provider rejected request") {
		t.Error("serialized ErrorDetails should still contain the error message")
	}
}

// Update-path regression: updateLogEntry must sanitize UpdateLogData.ErrorDetails
// before SerializeFields copies it into the error_details column update.
func TestUpdateLogEntrySanitizesErrorDetails(t *testing.T) {
	store := newTestStore(t)
	plugin := &LoggerPlugin{
		store:  store,
		logger: testLogger{},
	}

	requestID := "req-err-update"
	initial := &InitialLogData{
		Object:   "chat_completion",
		Provider: "openai",
		Model:    "gpt-4o-mini",
	}
	if err := plugin.insertInitialLogEntry(context.Background(), requestID, "", time.Now().UTC(), 0, nil, initial); err != nil {
		t.Fatalf("insertInitialLogEntry() error = %v", err)
	}

	update := &UpdateLogData{
		Status:       "error",
		ErrorDetails: errorWithRawPayloads(),
	}
	if err := plugin.updateLogEntry(context.Background(), requestID, "", "", 10, "", "", "", "", 0, nil, "", update, false); err != nil {
		t.Fatalf("updateLogEntry() error = %v", err)
	}

	logEntry, err := store.FindByID(context.Background(), requestID)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if strings.Contains(logEntry.ErrorDetails, "RAW_REQUEST_MARKER") ||
		strings.Contains(logEntry.ErrorDetails, "RAW_RESPONSE_MARKER") {
		t.Errorf("stored error_details must not contain raw payloads when content logging is disabled, got %q", logEntry.ErrorDetails)
	}
	if !strings.Contains(logEntry.ErrorDetails, "provider rejected request") {
		t.Errorf("stored error_details should still contain the error message, got %q", logEntry.ErrorDetails)
	}
}
