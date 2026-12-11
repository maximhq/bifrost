package lib

import (
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

const ClientSafeInternalErrorMessage = "internal server error"

// StampRootSpanError records the failure identity on the root span. A request
// rejected before dispatch has no llm.call span to carry it.
func StampRootSpanError(ctx *fasthttp.RequestCtx, bifrostErr *schemas.BifrostError) {
	if bifrostErr == nil {
		return
	}
	tracer, ok := ctx.UserValue(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if !ok || tracer == nil {
		return
	}
	traceID, _ := ctx.UserValue(schemas.BifrostContextKeyTraceID).(string)
	if traceID == "" {
		return
	}
	// A nil span ID resolves to the root span.
	span := tracer.SpanFromHandle(tracer.GetSpanHandleByID(traceID, nil))
	if span == nil {
		return
	}
	span.SetAttributes(schemas.RootSpanErrorAttributes(bifrostErr,
		schemas.ClassifyErrorType(bifrostErr, bifrostErr.ExtraFields.RequestType)))

	// A request that reached a provider already propagated its resolved identity up.
	ef := bifrostErr.ExtraFields
	if _, exists := span.GetAttribute(schemas.AttrRequestModel); !exists && ef.OriginalModelRequested != "" {
		span.SetAttribute(schemas.AttrRequestModel, ef.OriginalModelRequested)
	}
	if _, exists := span.GetAttribute(schemas.AttrProviderName); !exists && ef.Provider != "" {
		span.SetAttribute(schemas.AttrProviderName, schemas.OTelProviderName(ef.Provider))
		span.SetAttribute(schemas.AttrBifrostProviderName, string(ef.Provider))
	}
	// Lets metric connectors tag the operation instead of falling back to the route.
	if _, exists := span.GetAttribute(schemas.AttrLegacyRequestType); !exists && ef.RequestType != "" {
		span.SetAttribute(schemas.AttrLegacyRequestType, string(ef.RequestType))
	}
}

// SanitizeBifrostErrorForClient returns a copy safe to serialize to API clients.
// Internal errors can contain stack traces or database details; keep those in logs only.
func SanitizeBifrostErrorForClient(err *schemas.BifrostError) *schemas.BifrostError {
	if err == nil {
		return nil
	}

	sanitized := *err
	if err.ExtraFields.TimeoutSource != "" {
		sanitized.ExtraFields.RawRequest = nil
		sanitized.ExtraFields.RawResponse = nil
	}
	if err.Error != nil {
		errorField := *err.Error
		if err.ExtraFields.TimeoutSource != "" {
			errorField.Error = nil
			errorField.Param = nil
			if err.ExtraFields.TimeoutSource == schemas.TimeoutSourceUpstreamHTTP504 &&
				(errorField.Message == "" || strings.HasPrefix(errorField.Message, "provider API error: ") ||
					shouldHideErrorDetails(err, &errorField)) {
				errorField.Message = schemas.TimeoutSourceUpstreamHTTP504.SafeMessage()
			}
		} else if shouldHideErrorDetails(err, err.Error) {
			errorField.Message = ClientSafeInternalErrorMessage
			errorField.Error = nil
			errorField.Param = nil
		}
		sanitized.Error = &errorField
	}
	sanitized.ExtraFields.FallbackAttempts = sanitizeFallbackAttempts(err.ExtraFields.FallbackAttempts)

	return &sanitized
}

// sanitizeFallbackAttempts applies the same check to each fallback's message, which an exhausted
// chain copies onto the primary's error. The slice is copied only when a message has to be hidden,
// so the original error, which logging may still hold, is never changed.
func sanitizeFallbackAttempts(attempts []schemas.FallbackAttempt) []schemas.FallbackAttempt {
	var out []schemas.FallbackAttempt
	for i, attempt := range attempts {
		if !containsStackTrace(attempt.Message) && !containsSQLDetails(attempt.Message) {
			continue
		}
		if out == nil {
			out = slices.Clone(attempts)
		}
		out[i].Message = ClientSafeInternalErrorMessage
	}
	if out == nil {
		return attempts
	}
	return out
}

func shouldHideErrorDetails(_ *schemas.BifrostError, field *schemas.ErrorField) bool {
	message := field.Message
	if field.Error != nil {
		message += " " + field.Error.Error()
	}

	return containsStackTrace(message) || containsSQLDetails(message)
}

func containsStackTrace(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "stack trace") ||
		strings.Contains(lower, "traceback (most recent call last)") ||
		strings.Contains(lower, "runtime/debug.stack") ||
		strings.Contains(lower, "goroutine ") ||
		strings.Contains(lower, "panic:") ||
		strings.Contains(lower, ".go:")
}

func containsSQLDetails(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "sqlstate") ||
		strings.Contains(lower, "sql:") ||
		strings.Contains(lower, "pq:") ||
		strings.Contains(lower, "pgx:") ||
		strings.Contains(lower, "duplicate key value violates") ||
		strings.Contains(lower, "violates foreign key constraint") ||
		strings.Contains(lower, "violates unique constraint") ||
		strings.Contains(lower, "syntax error at or near") ||
		strings.Contains(lower, "relation does not exist") ||
		strings.Contains(lower, "database/sql")
}
