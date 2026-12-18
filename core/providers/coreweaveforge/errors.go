package coreweaveforge

import (
	"fmt"
	"strings"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// errorCode unmarshals a JSON error code that CoreWeave Forge may emit as either a
// string (e.g. "invalid_api_key", "") or an integer (e.g. 400, 403).
type errorCode string

func (c *errorCode) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*c = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := sonic.Unmarshal(data, &s); err != nil {
			return err
		}
		*c = errorCode(s)
		return nil
	}
	*c = errorCode(trimmed)
	return nil
}

// coreWeaveForgeErrorPayload holds the fields common to both CoreWeave Forge's wrapped
// ({"error": {...}}) and flat ({"message": ..., "type": ..., "code": ...}) error bodies.
type coreWeaveForgeErrorPayload struct {
	Message string    `json:"message,omitempty"`
	Type    string    `json:"type,omitempty"`
	Code    errorCode `json:"code,omitempty"`
	Param   any       `json:"param,omitempty"`
}

// coreWeaveForgeErrorResponse unmarshals either error shape returned by CoreWeave Forge.
type coreWeaveForgeErrorResponse struct {
	Error *coreWeaveForgeErrorPayload `json:"error,omitempty"`
	coreWeaveForgeErrorPayload
}

// parseCoreWeaveForgeError parses CoreWeave Forge HTTP error responses, normalizing both
// the OpenAI-wrapped shape and the flat gateway error shape (including numeric codes) into
// a *schemas.BifrostError.
func parseCoreWeaveForgeError(resp *fasthttp.Response) *schemas.BifrostError {
	var errResp coreWeaveForgeErrorResponse
	bifrostErr := providerUtils.HandleProviderAPIError(resp, &errResp)

	if bifrostErr.Error == nil {
		bifrostErr.Error = &schemas.ErrorField{}
	}

	payload := &errResp.coreWeaveForgeErrorPayload
	if errResp.Error != nil {
		payload = errResp.Error
	}

	if msg := strings.TrimSpace(payload.Message); msg != "" {
		bifrostErr.Error.Message = msg
	}
	if errType := strings.TrimSpace(payload.Type); errType != "" {
		bifrostErr.Error.Type = schemas.Ptr(errType)
	}
	if code := strings.TrimSpace(string(payload.Code)); code != "" {
		bifrostErr.Error.Code = schemas.Ptr(code)
	}
	if payload.Param != nil {
		bifrostErr.Error.Param = payload.Param
	}

	if strings.TrimSpace(bifrostErr.Error.Message) == "" {
		if bifrostErr.StatusCode != nil {
			bifrostErr.Error.Message = fmt.Sprintf("provider API error (status %d)", *bifrostErr.StatusCode)
		} else {
			bifrostErr.Error.Message = "provider API error"
		}
	}

	return bifrostErr
}
