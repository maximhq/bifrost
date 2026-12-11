package logstore

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hiddenTestError is a provider error carrying every part SanitizeHiddenError
// must drop: raw bodies, the wrapped Go error, the param, and a message long
// enough to be capped.
func hiddenTestError(message string) *schemas.BifrostError {
	status := 400
	errType := "invalid_request_error"
	code := "context_length_exceeded"
	return &schemas.BifrostError{
		StatusCode: &status,
		Error: &schemas.ErrorField{
			Type:    &errType,
			Code:    &code,
			Message: message,
			Error:   assert.AnError,
			Param:   "PARAM_MARKER",
		},
		ExtraFields: schemas.BifrostErrorExtraFields{
			Provider:               "openai",
			OriginalModelRequested: "gpt-4o",
			RequestType:            schemas.ChatCompletionRequest,
			RawRequest:             map[string]any{"messages": "RAW_REQUEST_MARKER"},
			RawResponse:            map[string]any{"body": "RAW_RESPONSE_MARKER"},
		},
	}
}

func TestSanitizeHiddenErrorKeepsSummaryOnly(t *testing.T) {
	long := strings.Repeat("x", MaxHiddenErrorMessageBytes+500)
	full := hiddenTestError(long)
	kept := SanitizeHiddenError(full)
	require.NotNil(t, kept)
	require.NotNil(t, kept.Error)

	assert.Len(t, kept.Error.Message, MaxHiddenErrorMessageBytes)
	assert.Equal(t, "invalid_request_error", *kept.Error.Type)
	assert.Equal(t, "context_length_exceeded", *kept.Error.Code)
	assert.Equal(t, 400, *kept.StatusCode)
	assert.Equal(t, schemas.ModelProvider("openai"), kept.ExtraFields.Provider)
	assert.Equal(t, "gpt-4o", kept.ExtraFields.OriginalModelRequested)
	assert.Equal(t, schemas.ChatCompletionRequest, kept.ExtraFields.RequestType)

	data, err := sonic.MarshalString(kept)
	require.NoError(t, err)
	for _, marker := range []string{"RAW_REQUEST_MARKER", "RAW_RESPONSE_MARKER", "PARAM_MARKER", assert.AnError.Error()} {
		assert.NotContains(t, data, marker)
	}
	// The input is left alone: a retained object still gets the full error.
	assert.Len(t, full.Error.Message, MaxHiddenErrorMessageBytes+500)
	assert.NotNil(t, full.ExtraFields.RawRequest)
}

func TestSanitizeHiddenErrorCapsAtRuneBoundary(t *testing.T) {
	// A 3-byte rune straddling the cap must be dropped whole, not split.
	message := strings.Repeat("a", MaxHiddenErrorMessageBytes-1) + "€"
	kept := SanitizeHiddenError(hiddenTestError(message))
	assert.Equal(t, strings.Repeat("a", MaxHiddenErrorMessageBytes-1), kept.Error.Message)
}

func TestSanitizeHiddenErrorDetailsRejectsMalformed(t *testing.T) {
	assert.Empty(t, sanitizeHiddenErrorDetails(""))
	assert.Empty(t, sanitizeHiddenErrorDetails("{not json"))
}
