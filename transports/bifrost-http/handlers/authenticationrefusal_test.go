package handlers

import (
	"context"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// observeRefusal runs handler behind the refusal observer and returns every refusal it recorded.
func observeRefusal(t *testing.T, ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler) []schemas.AuthenticationRefusal {
	t.Helper()
	var recorded []schemas.AuthenticationRefusal
	observer := authenticationRefusalObserver(func(_ *fasthttp.RequestCtx, refusal schemas.AuthenticationRefusal) {
		recorded = append(recorded, refusal)
	})
	observer(handler)(ctx)
	return recorded
}

// earlyRefusalMiddleware stands in for an authentication layer in front of a gateway: it refuses
// a request carrying x-test-early-refuse with a 401.
func earlyRefusalMiddleware(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		if len(ctx.Request.Header.Peek("x-test-early-refuse")) > 0 {
			ctx.SetStatusCode(fasthttp.StatusUnauthorized)
			ctx.SetBodyString("refused upstream")
			return
		}
		next(ctx)
	}
}

func TestAuthenticationRefusalObserverRecordsOnlyCredentialRefusals(t *testing.T) {
	SetLogger(&mockLogger{})
	answer := func(status int, marks ...func(*fasthttp.RequestCtx)) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			for _, mark := range marks {
				mark(ctx)
			}
			ctx.SetStatusCode(status)
		}
	}
	withReason := func(reason schemas.AuthenticationRefusalReason) func(*fasthttp.RequestCtx) {
		return func(ctx *fasthttp.RequestCtx) { SetAuthenticationRefusalReason(ctx, reason) }
	}

	for _, tc := range []struct {
		name    string
		handler fasthttp.RequestHandler
		want    []schemas.AuthenticationRefusal
	}{
		{
			name:    "401 before the gateway's authentication step is an earlier layer's refusal",
			handler: answer(fasthttp.StatusUnauthorized),
			want:    []schemas.AuthenticationRefusal{{Status: fasthttp.StatusUnauthorized, Reason: schemas.AuthenticationRefusalAuthenticationRefused}},
		},
		{
			name:    "403 before the gateway's authentication step is an earlier layer's refusal",
			handler: answer(fasthttp.StatusForbidden),
			want:    []schemas.AuthenticationRefusal{{Status: fasthttp.StatusForbidden, Reason: schemas.AuthenticationRefusalAuthenticationRefused}},
		},
		{
			name:    "401 after the gateway's authentication step without a reason is not a credential refusal",
			handler: answer(fasthttp.StatusUnauthorized, markAuthenticationStepReached),
		},
		{
			name:    "a reason is recorded with whatever status was sent",
			handler: answer(fasthttp.StatusBadRequest, markAuthenticationStepReached, withReason(schemas.AuthenticationRefusalCredentialInvalid)),
			want:    []schemas.AuthenticationRefusal{{Status: fasthttp.StatusBadRequest, Reason: schemas.AuthenticationRefusalCredentialInvalid}},
		},
		{
			name:    "503 without a reason is not recorded",
			handler: answer(fasthttp.StatusServiceUnavailable),
		},
		{
			name:    "200 is not recorded",
			handler: answer(fasthttp.StatusOK),
		},
		{
			name:    "an admitted request answered 401 is the pipeline's to record",
			handler: answer(fasthttp.StatusUnauthorized, markAuthenticationStepReached, markAuthenticationAdmitted),
		},
		{
			name:    "an admitted request is not recorded even with a reason",
			handler: answer(fasthttp.StatusUnauthorized, withReason(schemas.AuthenticationRefusalCredentialInvalid), markAuthenticationAdmitted),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorded := observeRefusal(t, &fasthttp.RequestCtx{}, tc.handler)
			assert.Equal(t, tc.want, recorded)
		})
	}
}

func TestAuthenticationRefusalObserverSkipsTheOriginRefusal(t *testing.T) {
	SetLogger(&mockLogger{})
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{AllowedOrigins: []string{"*"}}})
	handler := RefuseCrossOriginOnOpenInference(config)(func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(fasthttp.StatusOK) })
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetHost("gateway.internal:8080")
	ctx.Request.Header.Set("Origin", "https://example.com")
	assert.Empty(t, observeRefusal(t, ctx, handler))
	require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
}

func TestAuthenticationRefusalObserverRecoversFromARecordPanic(t *testing.T) {
	for _, withLogger := range []bool{true, false} {
		name := "without a logger"
		if withLogger {
			name = "with a logger"
		}
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { SetLogger(&mockLogger{}) })
			SetLogger(nil)
			if withLogger {
				SetLogger(&mockLogger{})
			}
			ctx := &fasthttp.RequestCtx{}
			observer := authenticationRefusalObserver(func(*fasthttp.RequestCtx, schemas.AuthenticationRefusal) {
				panic("recorder failed")
			})
			handler := observer(func(ctx *fasthttp.RequestCtx) {
				ctx.Response.Header.Set("WWW-Authenticate", `ApiKey name="x-bf-vk", in="header"`)
				ctx.SetStatusCode(fasthttp.StatusUnauthorized)
				ctx.SetBodyString(`{"error":"authentication required"}`)
			})
			require.NotPanics(t, func() { handler(ctx) })
			assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
			assert.Equal(t, `{"error":"authentication required"}`, string(ctx.Response.Body()))
			assert.Equal(t, `ApiKey name="x-bf-vk", in="header"`, string(ctx.Response.Header.Peek("WWW-Authenticate")))
		})
	}
}

func TestWithAuthenticationRefusalObserverSplicesAtClampedIndex(t *testing.T) {
	// Each middleware appends its name to the trace user value, so the order they ran in is
	// readable after the chain completes.
	named := func(name string) schemas.BifrostHTTPMiddleware {
		return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
			return func(ctx *fasthttp.RequestCtx) {
				order, _ := ctx.UserValue("order").([]string)
				ctx.SetUserValue("order", append(order, name))
				next(ctx)
			}
		}
	}
	middlewares := []schemas.BifrostHTTPMiddleware{named("a"), named("b"), named("c")}

	for _, tc := range []struct {
		name      string
		authStart int
		want      []string
	}{
		{"negative index goes first", -3, []string{"observer", "a", "b", "c"}},
		{"zero goes first", 0, []string{"observer", "a", "b", "c"}},
		{"middle index", 2, []string{"a", "b", "observer", "c"}},
		{"length goes last", 3, []string{"a", "b", "c", "observer"}},
		{"index past the end goes last", 99, []string{"a", "b", "c", "observer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := WithAuthenticationRefusalObserver(middlewares, tc.authStart, named("observer"))
			require.Len(t, chain, len(middlewares)+1)
			ctx := &fasthttp.RequestCtx{}
			handler := fasthttp.RequestHandler(func(*fasthttp.RequestCtx) {})
			for i := len(chain) - 1; i >= 0; i-- {
				handler = chain[i](handler)
			}
			handler(ctx)
			assert.Equal(t, tc.want, ctx.UserValue("order"))
		})
	}

	t.Run("the source chain is left as it was", func(t *testing.T) {
		source := make([]schemas.BifrostHTTPMiddleware, 2, 8)
		source[0], source[1] = named("a"), named("b")
		_ = WithAuthenticationRefusalObserver(source, 1, named("observer"))
		ctx := &fasthttp.RequestCtx{}
		handler := fasthttp.RequestHandler(func(*fasthttp.RequestCtx) {})
		for i := len(source) - 1; i >= 0; i-- {
			handler = source[i](handler)
		}
		handler(ctx)
		assert.Equal(t, []string{"a", "b"}, ctx.UserValue("order"))
	})

	t.Run("an empty chain holds only the observer", func(t *testing.T) {
		require.Len(t, WithAuthenticationRefusalObserver(nil, 5, named("observer")), 1)
	})
}

// identityKeys are values a request carries that a recorded refusal must never carry.
var identityKeys = []schemas.BifrostContextKey{
	schemas.BifrostContextKeyVirtualKey,
	schemas.BifrostContextKeyUserID,
	schemas.BifrostContextKeyAcceptedCredential,
	schemas.BifrostContextKeyRequestHeaders,
	schemas.BifrostContextKeyExtraHeaders,
	schemas.BifrostContextKeyMCPExtraHeaders,
	schemas.BifrostContextKeyUserName,
	schemas.BifrostContextKeyCallingAgentClientID,
	schemas.BifrostContextKeyCallingAgentName,
}

func TestAuthenticationRefusalContextCarriesOnlyTraceLinkageAndRequestID(t *testing.T) {
	tracer := schemas.Tracer(&schemas.NoOpTracer{})
	source := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	source.SetValue(schemas.BifrostContextKeyTracer, tracer)
	source.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
	source.SetValue(schemas.BifrostContextKeySpanID, "span-1")
	source.SetValue(schemas.BifrostContextKeyParentSpanID, "parent-1")
	source.SetValue(schemas.BifrostContextKeyExportTraceID, "export-1")
	source.SetValue(schemas.BifrostContextKeyRequestID, "request-1")
	source.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-secret")
	source.SetValue(schemas.BifrostContextKeyUserID, "user-1")
	source.SetValue(schemas.BifrostContextKeyAcceptedCredential, schemas.AcceptedBifrostCredential{Header: "x-bf-vk", Value: "sk-bf-secret"})
	source.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{"x-bf-vk": "sk-bf-secret"})
	source.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"authorization": {"Bearer upstream"}})
	source.SetValue(schemas.BifrostContextKeyMCPExtraHeaders, map[string][]string{"authorization": {"Bearer upstream"}})
	source.SetValue(schemas.BifrostContextKeyUserName, "User One")
	source.SetValue(schemas.BifrostContextKeyCallingAgentClientID, "client-a")
	source.SetValue(schemas.BifrostContextKeyCallingAgentName, "planner")
	require.True(t, source.SetGrant(grant.New()))

	refusalCtx := authenticationRefusalContext(source)
	assert.Same(t, tracer, refusalCtx.Value(schemas.BifrostContextKeyTracer))
	assert.Equal(t, "trace-1", refusalCtx.Value(schemas.BifrostContextKeyTraceID))
	assert.Equal(t, "span-1", refusalCtx.Value(schemas.BifrostContextKeySpanID))
	assert.Equal(t, "parent-1", refusalCtx.Value(schemas.BifrostContextKeyParentSpanID))
	assert.Equal(t, "export-1", refusalCtx.Value(schemas.BifrostContextKeyExportTraceID))
	assert.Equal(t, "request-1", refusalCtx.Value(schemas.BifrostContextKeyRequestID))
	for _, key := range identityKeys {
		assert.Nil(t, refusalCtx.Value(key), key)
	}
	assert.Nil(t, refusalCtx.Grant())

	t.Run("an empty source yields an empty context", func(t *testing.T) {
		empty := authenticationRefusalContext(context.Background())
		assert.Nil(t, empty.Value(schemas.BifrostContextKeyTraceID))
		assert.Nil(t, empty.Value(schemas.BifrostContextKeyRequestID))
	})
}

// An HTTP refusal is recorded under the x-request-id the tracing middleware set, falling back to
// the request ID user value.
func TestHTTPAuthenticationRefusalContextTakesTheRequestIDHeader(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-request-id", "req-from-header")
	ctx.SetUserValue(schemas.BifrostContextKeyRequestID, "req-from-value")
	assert.Equal(t, "req-from-header", httpAuthenticationRefusalContext(ctx).Value(schemas.BifrostContextKeyRequestID))

	ctx.Request.Header.Del("x-request-id")
	assert.Equal(t, "req-from-value", httpAuthenticationRefusalContext(ctx).Value(schemas.BifrostContextKeyRequestID))
}

// A refused request's body is read to name its operation only when it is already buffered or a
// stream short enough to read; a long or unsized stream is left unread.
func TestRefusalBodyLeavesLargeStreamsUnread(t *testing.T) {
	const body = `{"method":"SendMessage"}`
	buffered := &fasthttp.RequestCtx{}
	buffered.Request.SetBodyString(body)
	assert.Equal(t, body, string(refusalBody(buffered)))

	for _, tc := range []struct {
		name   string
		length int
		want   string
	}{
		{"a short stream is read", len(body), body},
		{"a stream of unknown length is not read", -1, ""},
		{"a stream longer than the bound is not read", maxRefusalBodyBytes + 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBodyStream(strings.NewReader(body), tc.length)
			assert.Equal(t, tc.want, string(refusalBody(ctx)))
		})
	}
}
