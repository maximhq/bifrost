package gemini

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// GeminiStreamAPIError is an error payload Gemini delivers inside an HTTP 200
// stream body (e.g. mid-stream 429 RESOURCE_EXHAUSTED quota aborts). It keeps
// the upstream code/status/message so they can be preserved on the wire.
type GeminiStreamAPIError struct {
	Err *GeminiGenerationErrorStruct
}

func (e *GeminiStreamAPIError) Error() string {
	return fmt.Sprintf("gemini api error: %d %s - %s", e.Err.Code, e.Err.Status, e.Err.Message)
}

// GeminiStreamUnstructuredAPIError is an error chunk of a Gemini stream whose
// "error" value is not the structured error object: Detail is that value as text.
type GeminiStreamUnstructuredAPIError struct {
	Detail string
}

// Error returns the upstream's error value.
func (e *GeminiStreamUnstructuredAPIError) Error() string {
	return "gemini api error: " + e.Detail
}

// isGeminiStreamAPIError reports whether err is an error the upstream sent in the
// stream (structured or not), told apart from a chunk that failed to decode by its
// type, never by its text.
func isGeminiStreamAPIError(err error) bool {
	var structured *GeminiStreamAPIError
	var unstructured *GeminiStreamUnstructuredAPIError
	return errors.As(err, &structured) || errors.As(err, &unstructured)
}

// ApplyRetryInfo records the delay a google.rpc.RetryInfo error detail asks for as the
// error's retry hint. It is Google's own answer for that error, so it replaces a hint read
// from a retry header.
func ApplyRetryInfo(bifrostErr *schemas.BifrostError, details []GeminiGenerationErrorDetails) {
	for _, detail := range details {
		if detail.Type != googleRetryInfoType {
			continue
		}
		if delay, err := time.ParseDuration(detail.RetryDelay); err == nil {
			providerUtils.SetRetryAfter(bifrostErr, delay)
		}
		return
	}
}

// toGeminiStreamBifrostError builds the BifrostError for an error payload
// detected in a stream chunk, preserving the upstream code/status/message
// (e.g. mid-stream 429s) when the payload parsed as a typed API error.
func toGeminiStreamBifrostError(err error) *schemas.BifrostError {
	bifrostErr := &schemas.BifrostError{
		Type:           schemas.Ptr("gemini_api_error"),
		IsBifrostError: false,
		Error: &schemas.ErrorField{
			Message: err.Error(),
			Error:   err,
		},
	}
	var apiErr *GeminiStreamAPIError
	if errors.As(err, &apiErr) {
		bifrostErr.StatusCode = schemas.Ptr(apiErr.Err.Code)
		bifrostErr.Error.Code = schemas.Ptr(strconv.Itoa(apiErr.Err.Code))
		bifrostErr.Error.Message = apiErr.Err.Message
		if apiErr.Err.Status != "" {
			bifrostErr.Error.Type = schemas.Ptr(apiErr.Err.Status)
		}
		ApplyRetryInfo(bifrostErr, apiErr.Err.Details)
	}
	// No usable status: the payload did not parse as a typed API error, or it parsed
	// with "code" omitted, which Code's int zero value cannot distinguish from a real
	// status. Either way ClassifyFailure has nothing to act on, so the failure is never
	// retried — and a zero here is only saved from a caller 400 by status normalization.
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode == 0 {
		bifrostErr.StatusCode = schemas.Ptr(fasthttp.StatusBadGateway)
	}
	return bifrostErr
}

// ToGeminiError derives a GeminiGenerationError from a BifrostError
func ToGeminiError(bifrostErr *schemas.BifrostError) *GeminiGenerationError {
	if bifrostErr == nil {
		return nil
	}
	code := 500
	status := ""
	if bifrostErr.Error != nil && bifrostErr.Error.Type != nil {
		status = *bifrostErr.Error.Type
	}
	message := ""
	if bifrostErr.Error != nil && bifrostErr.Error.Message != "" {
		message = bifrostErr.Error.Message
	}
	if bifrostErr.StatusCode != nil {
		code = *bifrostErr.StatusCode
	}
	return &GeminiGenerationError{
		Error: &GeminiGenerationErrorStruct{
			Code:    code,
			Message: message,
			Status:  status,
		},
	}
}

// parseGeminiDecisionError parses a decisions error. The decisions endpoint
// answers with {"error": {"code": "invalid_request", "message": ...}}, whose code
// is a string ("invalid_request", "not_found", or a safety reason such as
// "safety") that parseGeminiError's numeric code cannot hold, so the string
// becomes the error's code. An error with a numeric code, such as a rejected API
// key, is Google's usual shape and goes through parseGeminiError unchanged.
func parseGeminiDecisionError(resp *fasthttp.Response) *schemas.BifrostError {
	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil || gjson.GetBytes(body, "error.code").Type != gjson.String {
		return parseGeminiError(resp)
	}
	var errorResp GeminiDecisionError
	bifrostErr := providerUtils.HandleProviderAPIError(resp, &errorResp)
	if errorResp.Error != nil {
		if bifrostErr.Error == nil {
			bifrostErr.Error = &schemas.ErrorField{}
		}
		bifrostErr.Error.Code = schemas.Ptr(errorResp.Error.Code)
		bifrostErr.Error.Message = errorResp.Error.Message
	}
	return bifrostErr
}

// parseGeminiError parses Gemini error responses
func parseGeminiError(resp *fasthttp.Response) *schemas.BifrostError {
	// Try to parse as []GeminiGenerationError
	var errorResps []GeminiGenerationError
	bifrostErr := providerUtils.HandleProviderAPIError(resp, &errorResps)
	if len(errorResps) > 0 {
		var message string
		var firstError *GeminiGenerationErrorStruct
		for _, errorResp := range errorResps {
			if errorResp.Error != nil {
				if firstError == nil {
					firstError = errorResp.Error
				}
				message = message + errorResp.Error.Message + "\n"
			}
		}
		// Trim trailing newline
		message = strings.TrimSuffix(message, "\n")
		if bifrostErr.Error == nil {
			bifrostErr.Error = &schemas.ErrorField{}
		}
		// Set Code from first error if available
		if firstError != nil {
			bifrostErr.Error.Code = schemas.Ptr(strconv.Itoa(firstError.Code))
			if firstError.Status != "" {
				bifrostErr.Error.Type = schemas.Ptr(firstError.Status)
			}
			ApplyRetryInfo(bifrostErr, firstError.Details)
		}
		// Set Message to trimmed concatenated message
		bifrostErr.Error.Message = message
		return bifrostErr
	}

	// Try to parse as GeminiGenerationError
	var errorResp GeminiGenerationError
	bifrostErr = providerUtils.HandleProviderAPIError(resp, &errorResp)
	if errorResp.Error != nil {
		if bifrostErr.Error == nil {
			bifrostErr.Error = &schemas.ErrorField{}
		}
		bifrostErr.Error.Code = schemas.Ptr(strconv.Itoa(errorResp.Error.Code))
		bifrostErr.Error.Message = errorResp.Error.Message
		if errorResp.Error.Status != "" {
			bifrostErr.Error.Type = schemas.Ptr(errorResp.Error.Status)
		}
		ApplyRetryInfo(bifrostErr, errorResp.Error.Details)
	}
	return bifrostErr
}
