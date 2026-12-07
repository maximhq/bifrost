package handlers

import (
	"context"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// Gateway authentication refusals are decided before the A2A and MCP plugin
// pipelines run, so the pipelines never see them. The observer below wraps a
// gateway's routes from the point where authentication starts and, once the
// handlers after it have set the response, records a refused request through
// the protocol's own pipeline so it leaves a log row, an operation span and
// metrics. Recording happens before the response is sent and never changes it.
//
// Three request-scoped marks drive the decision:
//   - reason: why the request is being refused, set just before the refusal is
//     written (by the gateway, or by an earlier authentication layer).
//   - reached: the gateway's own authentication step ran. A 401/403 that a
//     later step produced without a reason (an origin check, a governance
//     denial) is not an authentication refusal.
//   - admitted: the gateway accepted the credentials; anything after that is
//     recorded by the pipeline itself.
//   - not an authentication refusal: a step that refuses for another reason
//     (the origin check) answers before the gateway's step, so it says so.

type authenticationRefusalUserValue string

const (
	authenticationRefusalReasonKey authenticationRefusalUserValue = "bifrost-authentication-refusal-reason"
	authenticationStepReachedKey   authenticationRefusalUserValue = "bifrost-authentication-step-reached"
	authenticationAdmittedKey      authenticationRefusalUserValue = "bifrost-authentication-admitted"
	notAuthenticationRefusalKey    authenticationRefusalUserValue = "bifrost-not-authentication-refusal"
)

// SetAuthenticationRefusalReason records why the request is about to be refused
// for its credentials. A request refused with a reason is recorded whatever
// status it is answered with; without one, only a 401 or 403 sent before the
// gateway's own authentication step is recorded, as authentication_refused.
func SetAuthenticationRefusalReason(ctx *fasthttp.RequestCtx, reason schemas.AuthenticationRefusalReason) {
	ctx.SetUserValue(authenticationRefusalReasonKey, reason)
}

// markAuthenticationStepReached records that the gateway's own authentication
// step ran for this request.
func markAuthenticationStepReached(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(authenticationStepReachedKey, true)
}

// markAuthenticationAdmitted records that the gateway accepted the request's
// credentials.
func markAuthenticationAdmitted(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(authenticationAdmittedKey, true)
}

// markNotAnAuthenticationRefusal records that the request is refused for a
// reason other than its credentials, so the observer does not record it.
func markNotAnAuthenticationRefusal(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(notAuthenticationRefusalKey, true)
}

// authenticationRefusalObserver returns the middleware that records refused
// requests. record identifies the refused operation and records it; it runs
// once the response is set, and a panic in it is logged rather than
// propagated, because nothing it does may change the answer the caller gets.
func authenticationRefusalObserver(record func(ctx *fasthttp.RequestCtx, refusal schemas.AuthenticationRefusal)) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			next(ctx)
			status := ctx.Response.StatusCode()
			reason, _ := ctx.UserValue(authenticationRefusalReasonKey).(schemas.AuthenticationRefusalReason)
			if reason == "" && status != fasthttp.StatusUnauthorized && status != fasthttp.StatusForbidden {
				return
			}
			if ctx.UserValue(authenticationAdmittedKey) != nil || ctx.UserValue(notAuthenticationRefusalKey) != nil {
				return
			}
			if reason == "" {
				if ctx.UserValue(authenticationStepReachedKey) != nil {
					return
				}
				reason = schemas.AuthenticationRefusalAuthenticationRefused
			}
			defer func() {
				if r := recover(); r != nil && logger != nil {
					logger.Warn("failed to record authentication refusal for %s: %v", ctx.Path(), r)
				}
			}()
			record(ctx, schemas.AuthenticationRefusal{Status: status, Reason: reason})
		}
	}
}

// maxRefusalBodyBytes bounds how much of a refused request's unread body is read to name the
// operation it asked for.
const maxRefusalBodyBytes = 64 << 10

// refusalBody returns a refused request's body so its operation can be named. A body still being
// streamed is read only when its declared length is at most maxRefusalBodyBytes; otherwise nil is
// returned, so a refused caller cannot make the gateway read a large body it would never read.
func refusalBody(ctx *fasthttp.RequestCtx) []byte {
	if ctx.Request.IsBodyStream() {
		if length := ctx.Request.Header.ContentLength(); length < 0 || length > maxRefusalBodyBytes {
			return nil
		}
	}
	return ctx.PostBody()
}

// WithAuthenticationRefusalObserver returns a copy of middlewares with the
// observer inserted at authStart, the index where authentication starts, so it
// sees every refusal from that point on. Out-of-range indexes are clamped, as
// for the client gateway bearer check.
func WithAuthenticationRefusalObserver(middlewares []schemas.BifrostHTTPMiddleware, authStart int, observer schemas.BifrostHTTPMiddleware) []schemas.BifrostHTTPMiddleware {
	authStart = min(max(authStart, 0), len(middlewares))
	chain := make([]schemas.BifrostHTTPMiddleware, 0, len(middlewares)+1)
	chain = append(chain, middlewares[:authStart]...)
	chain = append(chain, observer)
	return append(chain, middlewares[authStart:]...)
}

// authenticationRefusalContext builds the context a refusal is recorded with.
// It carries only the trace linkage and request ID from source: no headers,
// credentials, identity or body, so nothing the caller presented reaches a
// plugin, log row or span.
func authenticationRefusalContext(source context.Context) *schemas.BifrostContext {
	refusalCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, key := range []schemas.BifrostContextKey{
		schemas.BifrostContextKeyTracer,
		schemas.BifrostContextKeyTraceID,
		schemas.BifrostContextKeySpanID,
		schemas.BifrostContextKeyParentSpanID,
		schemas.BifrostContextKeyExportTraceID,
		schemas.BifrostContextKeyRequestID,
	} {
		if value := source.Value(key); value != nil {
			refusalCtx.SetValue(key, value)
		}
	}
	return refusalCtx
}

// httpAuthenticationRefusalContext is authenticationRefusalContext for an HTTP
// request, whose request ID is the x-request-id the tracing middleware set.
func httpAuthenticationRefusalContext(ctx *fasthttp.RequestCtx) *schemas.BifrostContext {
	refusalCtx := authenticationRefusalContext(ctx)
	if requestID := string(ctx.Request.Header.Peek("x-request-id")); requestID != "" {
		refusalCtx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	}
	return refusalCtx
}
