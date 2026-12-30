package logstore

import (
	"context"
	"strings"
	"testing"
	"time"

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

// With retention off the hybrid store uploads nothing for a hidden entry, on
// insert and on a later update, and the DB row still shows the error.
func TestHybrid_ContentDroppedUploadsNothing(t *testing.T) {
	hybrid, inner, objStore := newTestHybrid(t)
	ctx := context.Background()

	entry := newContentHiddenTestEntry("dropped-err")
	entry.InputHistoryParsed = nil
	entry.OutputMessageParsed = nil
	entry.EmbeddingInputParsed = nil
	entry.ContentHidden = true
	entry.ContentDropped = true
	entry.Status = "error"
	entry.ErrorDetailsParsed = hiddenTestError("rate limited")
	entry.PluginLogs = `{"p":"PLUGIN_MARKER"}`
	entry.TokenUsageParsed = billingTestUsage()
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))

	batch := newContentHiddenTestEntry("dropped-batch")
	batch.InputHistoryParsed = nil
	batch.OutputMessageParsed = nil
	batch.EmbeddingInputParsed = nil
	batch.ContentHidden = true
	batch.ContentDropped = true
	batch.Status = "processing"
	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{batch}))

	update := &Log{ID: "dropped-batch", Status: "error", ContentHidden: true, ContentDropped: true, ErrorDetailsParsed: hiddenTestError("upstream timeout"), PluginLogs: `{"p":"PLUGIN_MARKER"}`}
	require.NoError(t, hybrid.BatchUpdate(ctx, []*Log{update}))

	for id, message := range map[string]string{"dropped-err": "rate limited", "dropped-batch": "upstream timeout"} {
		row, err := inner.FindByID(ctx, id)
		require.NoError(t, err)
		assert.True(t, row.ContentHidden)
		assert.False(t, row.HasObject, "%s: nothing was uploaded", id)
		assert.Contains(t, row.ErrorDetails, message)
		assert.NotContains(t, row.ErrorDetails, "RAW_REQUEST_MARKER")
		assert.Empty(t, row.PluginLogs)
	}
	row, err := inner.FindByID(ctx, "dropped-err")
	require.NoError(t, err)
	assert.NotEmpty(t, row.TokenUsage, "pricing metadata stays in the row")

	// Close drains the upload queue, so an upload that was queued has landed.
	require.NoError(t, hybrid.Close(ctx))
	assert.Equal(t, 0, objStore.Len(), "a dropped entry must not reach object storage")
}

// A hidden relay row keeps the cut-down error in the DB. Without retention it
// has nothing to offload; with it, the full error goes to the object.
func TestRelayHiddenErrorStaysInRow(t *testing.T) {
	full := hiddenTestError("bad gateway")
	sanitized := SanitizeHiddenError(full)

	dropped := &RelayLog{ID: "relay-dropped", ContentHidden: true, ErrorDetailsParsed: sanitized}
	assert.False(t, RelayLogHasPayload(dropped), "a dropped hidden relay row has nothing to upload")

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

// With retention off a matching object-storage route still gets a copy, and
// that copy is the content-free DB row: the trimmed error, never the full
// error, plugin logs or guardrail debug the entry carried.
func TestHybridRoutes_DroppedEntryCopiesContentFreeRow(t *testing.T) {
	hybrid, inner, primary, stores := newTestHybridWithRoutes(t, nil, map[string]ObjectStorageRouteMatch{
		"bad-requests": {StatusCodes: []int{400}},
	})
	ctx := context.Background()
	at := time.Now().UTC()

	entry := chatEntry("dropped-routed", at, "error", "")
	entry.InputHistoryParsed = nil
	entry.ContentHidden = true
	entry.ContentDropped = true
	entry.ErrorDetailsParsed = hiddenTestError("bad request")
	entry.PluginLogs = `{"p":"PLUGIN_MARKER"}`
	entry.GuardrailDebug = `{"matched":"GUARDRAIL_MARKER"}`
	require.NoError(t, hybrid.Create(ctx, entry))

	copied := routeCopy(t, stores["bad-requests"], "bad-requests", at, "dropped-routed", func(map[string]string) bool { return true })
	assert.Contains(t, copied["error_details"], "bad request", "the route copy keeps the trimmed error")
	for _, marker := range []string{"PARAM_MARKER", "RAW_REQUEST_MARKER", "PLUGIN_MARKER", "GUARDRAIL_MARKER"} {
		for field, value := range copied {
			assert.NotContains(t, value, marker, "route copy field %s", field)
		}
	}

	row, err := inner.FindByID(ctx, "dropped-routed")
	require.NoError(t, err)
	assert.False(t, row.HasObject)
	require.NoError(t, hybrid.Close(ctx))
	assert.Zero(t, primary.Len(), "the primary bucket gets nothing")
}
