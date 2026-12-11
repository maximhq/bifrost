package logstore

import (
	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
)

// MaxHiddenErrorMessageBytes caps the error message a content-hidden row keeps
// in the database. Some providers quote the caller's input back in validation
// errors, so an unbounded message could carry a prompt into the row.
const MaxHiddenErrorMessageBytes = 2048

// SanitizeHiddenError reduces err to what a log row may keep when content
// logging is off: the message (capped at MaxHiddenErrorMessageBytes), the
// error type and code, the HTTP status, and the provider, model, routing info
// and request type. Everything else is dropped: the raw request and response
// bodies, the wrapped Go error (it can quote a provider body) and the param the
// error points at. A failed request then still says why it failed
// without the row holding content. err itself is not modified.
func SanitizeHiddenError(err *schemas.BifrostError) *schemas.BifrostError {
	if err == nil {
		return nil
	}
	kept := &schemas.BifrostError{
		Type:           err.Type,
		IsBifrostError: err.IsBifrostError,
		StatusCode:     err.StatusCode,
		ExtraFields: schemas.BifrostErrorExtraFields{
			RoutingInfo:            err.ExtraFields.RoutingInfo,
			Provider:               err.ExtraFields.Provider,
			OriginalModelRequested: err.ExtraFields.OriginalModelRequested,
			ResolvedModelUsed:      err.ExtraFields.ResolvedModelUsed,
			RequestType:            err.ExtraFields.RequestType,
			MCPRequestType:         err.ExtraFields.MCPRequestType,
		},
	}
	if err.Error != nil {
		kept.Error = &schemas.ErrorField{
			Type:    err.Error.Type,
			Code:    err.Error.Code,
			Message: truncateTag(err.Error.Message, MaxHiddenErrorMessageBytes),
		}
	}
	return kept
}

// sanitizeHiddenErrorDetails is SanitizeHiddenError for a serialized error. It
// returns "" when errorDetails is empty or cannot be parsed, so a malformed
// value never reaches the row unsanitized.
func sanitizeHiddenErrorDetails(errorDetails string) string {
	if errorDetails == "" {
		return ""
	}
	var full schemas.BifrostError
	if err := sonic.UnmarshalString(errorDetails, &full); err != nil {
		return ""
	}
	out, err := sonic.MarshalString(SanitizeHiddenError(&full))
	if err != nil {
		return ""
	}
	return out
}
