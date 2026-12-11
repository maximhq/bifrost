package logstore

import (
	"context"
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

// A hidden row whose content is retained keeps a cut-down error in the DB row,
// which reads serve, and the full error in the object.
func TestHybrid_ContentHiddenRetainedKeepsSanitizedError(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	defer hybrid.Close(context.Background())
	ctx := context.Background()

	entry := newContentHiddenTestEntry("hidden-err")
	entry.ContentHidden = true
	entry.Status = "error"
	entry.ErrorDetailsParsed = hiddenTestError("prompt too long")
	entry.GuardrailDebug = `{"matched":"GUARDRAIL_MARKER"}`
	entry.PluginLogs = `{"p":"PLUGIN_MARKER"}`
	entry.RoutingEngineLogs = "ROUTING_MARKER"
	require.NoError(t, entry.SerializeFields())

	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
	waitForOffload(t, inner, "hidden-err")
	require.Equal(t, 1, objStore.Len())

	dbRow, err := inner.FindByID(ctx, "hidden-err")
	require.NoError(t, err)
	assert.Contains(t, dbRow.ErrorDetails, "prompt too long")
	assert.NotContains(t, dbRow.ErrorDetails, "RAW_REQUEST_MARKER")
	assert.NotContains(t, dbRow.ErrorDetails, "PARAM_MARKER")
	assert.Empty(t, dbRow.GuardrailDebug)
	assert.Empty(t, dbRow.PluginLogs)
	assert.Empty(t, dbRow.RoutingEngineLogs)

	found, err := hybrid.FindByID(ctx, "hidden-err")
	require.NoError(t, err)
	require.NotNil(t, found.ErrorDetailsParsed)
	require.NotNil(t, found.ErrorDetailsParsed.Error)
	assert.Equal(t, "prompt too long", found.ErrorDetailsParsed.Error.Message)
	assert.Equal(t, 400, *found.ErrorDetailsParsed.StatusCode)

	data, err := objStore.Get(ctx, ObjectKey("test", entry.Timestamp, "hidden-err"))
	require.NoError(t, err)
	var payload map[string]string
	require.NoError(t, sonic.Unmarshal(data, &payload))
	assert.Contains(t, payload["error_details"], "PARAM_MARKER", "the object keeps the full error")
	assert.Contains(t, payload["plugin_logs"], "PLUGIN_MARKER")
}

// A hidden relay row keeps the cut-down error in the DB; with retention, the
// full error goes to the object.
func TestRelayHiddenErrorStaysInRow(t *testing.T) {
	full := hiddenTestError("bad gateway")
	sanitized := SanitizeHiddenError(full)

	retained := &RelayLog{ID: "relay-retained", ContentHidden: true, ErrorDetailsParsed: sanitized, RetainedErrorDetails: full}
	require.True(t, RelayLogHasPayload(retained))
	data, err := MarshalRelayLogPayload(retained)
	require.NoError(t, err)
	assert.Contains(t, string(data), "PARAM_MARKER", "the object keeps the full error")

	// A full error reaching the DB form is cut down there too.
	row := &RelayLog{ID: "relay-row", ContentHidden: true, ErrorDetailsParsed: full}
	PrepareRelayLogDBEntry(row, "key")
	require.NotNil(t, row.ErrorDetailsParsed)
	assert.Equal(t, "bad gateway", row.ErrorDetailsParsed.Error.Message)
	assert.Nil(t, row.ErrorDetailsParsed.ExtraFields.RawRequest)
	assert.Nil(t, row.ErrorDetailsParsed.Error.Param)
}
