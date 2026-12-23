package utils

import (
	"fmt"
	"strconv"

	"github.com/maximhq/bifrost/core/schemas"
)

// payloadParseError describes a provider payload that failed to parse without
// quoting it: only the parser error's Go type and the payload's length.
type payloadParseError struct {
	kind string
	size int
}

// Error returns the description, which never holds payload bytes.
func (e *payloadParseError) Error() string {
	return "failed to parse a provider payload: " + e.kind + ", " + strconv.Itoa(e.size) + " bytes"
}

// PayloadParseError describes a provider payload (a stream event, a batch result
// line) that failed to parse by the parser error's type and the payload's length
// only. A JSON parser's error text quotes the bytes around the failure, which can
// be the conversation or a credential, so the returned error neither holds nor
// wraps it: it is safe to log and to return to the caller and the post-hooks.
func PayloadParseError(err error, payloadLen int) error {
	return &payloadParseError{kind: fmt.Sprintf("%T", err), size: payloadLen}
}

// NewPayloadUnmarshalError is the error for a provider response that failed to parse:
// schemas.ErrProviderResponseUnmarshal carrying PayloadParseError, so neither the
// message nor the wrapped error quotes the payload (the wrapped error is sent to the
// caller as the error's "error" field and reaches the logs). A nil err, for a payload
// that parsed but was refused, wraps nothing.
func NewPayloadUnmarshalError(err error, payloadLen int) *schemas.BifrostError {
	if err == nil {
		return NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, nil)
	}
	return NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, PayloadParseError(err, payloadLen))
}

// NewPayloadRawResponseUnmarshalError is NewPayloadUnmarshalError for the optional raw
// response parse (sendBackRawResponse): schemas.ErrProviderRawResponseUnmarshal carrying
// PayloadParseError, so the error quotes no payload either.
func NewPayloadRawResponseUnmarshalError(err error, payloadLen int) *schemas.BifrostError {
	if err == nil {
		return NewBifrostOperationError(schemas.ErrProviderRawResponseUnmarshal, nil)
	}
	return NewBifrostOperationError(schemas.ErrProviderRawResponseUnmarshal, PayloadParseError(err, payloadLen))
}
