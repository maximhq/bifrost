package handlers

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	cryptoRand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/fasthttp/router"
	"github.com/fasthttp/websocket"
	"github.com/klauspost/compress/zstd"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/temptoken"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// mockLogger is a mock implementation of schemas.Logger for testing
type mockLogger struct{}

func (m *mockLogger) Debug(format string, args ...any)                  {}
func (m *mockLogger) Info(format string, args ...any)                   {}
func (m *mockLogger) Warn(format string, args ...any)                   {}
func (m *mockLogger) Error(format string, args ...any)                  {}
func (m *mockLogger) Fatal(format string, args ...any)                  {}
func (m *mockLogger) SetLevel(level schemas.LogLevel)                   {}
func (m *mockLogger) SetOutputType(outputType schemas.LoggerOutputType) {}
func (m *mockLogger) LogHTTPRequest(level schemas.LogLevel, msg string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// TestCorsMiddleware_LocalhostOrigins tests that localhost origins are always allowed
func TestCorsMiddleware_LocalhostOrigins(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{},
	}})

	SetLogger(&mockLogger{})

	localhostOrigins := []string{
		"http://localhost:3000",
		"https://localhost:3000",
		"http://127.0.0.1:8080",
		"http://0.0.0.0:5000",
		"https://127.0.0.1:3000",
	}

	for _, origin := range localhostOrigins {
		t.Run(origin, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.Set("Origin", origin)

			nextCalled := false
			next := func(ctx *fasthttp.RequestCtx) {
				nextCalled = true
			}

			middleware := NewCorsMiddleware(config).Middleware()
			handler := middleware(next)
			handler(ctx)

			// Check CORS headers are set
			if string(ctx.Response.Header.Peek("Access-Control-Allow-Origin")) != origin {
				t.Errorf("Expected Access-Control-Allow-Origin to be %s, got %s", origin, string(ctx.Response.Header.Peek("Access-Control-Allow-Origin")))
			}
			if string(ctx.Response.Header.Peek("Access-Control-Allow-Methods")) != "GET, POST, PUT, DELETE, PATCH, OPTIONS, HEAD" {
				t.Errorf("Access-Control-Allow-Methods header not set correctly")
			}
			if string(ctx.Response.Header.Peek("Access-Control-Allow-Headers")) != "Content-Type, Authorization, X-Requested-With, X-Stainless-Timeout, X-Api-Key, X-OpenAI-Agents-SDK, X-Operation-ID, X-Bifrost-View-As, X-Bifrost-Setup-Token, MCP-Protocol-Version, Mcp-Session-Id, Mcp-Method, Mcp-Name, Last-Event-ID" {
				t.Errorf("Access-Control-Allow-Headers header not set correctly")
			}
			if string(ctx.Response.Header.Peek("Access-Control-Allow-Credentials")) != "true" {
				t.Errorf("Access-Control-Allow-Credentials header not set correctly")
			}
			if string(ctx.Response.Header.Peek("Access-Control-Max-Age")) != "86400" {
				t.Errorf("Access-Control-Max-Age header not set correctly")
			}

			// Check next handler was called
			if !nextCalled {
				t.Error("Next handler was not called")
			}
		})
	}
}

// TestCorsMiddleware_ExposesBifrostResponseHeaders pins that a cross-origin browser client can
// read the gateway's x-bifrost-* response headers. With client.extra_fields_placement =
// "headers" they are the only place extra_fields reaches the client, and a browser hides any
// response header that Access-Control-Expose-Headers does not list.
func TestCorsMiddleware_ExposesBifrostResponseHeaders(t *testing.T) {
	SetLogger(&mockLogger{})
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{AllowedOrigins: []string{"https://app.example.com"}}})
	handler := NewCorsMiddleware(config).Middleware()(func(ctx *fasthttp.RequestCtx) {})

	for _, origin := range []string{"https://app.example.com", "http://localhost:3000"} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.Set("Origin", origin)
		handler(ctx)
		exposed := strings.Split(string(ctx.Response.Header.Peek("Access-Control-Expose-Headers")), ", ")
		for _, name := range []string{
			"x-bifrost-request-id", "x-bifrost-trace-id", "x-bifrost-provider", "x-bifrost-request-type",
			"x-bifrost-routing-info-provider", "x-bifrost-routing-info-model", "x-bifrost-cache-hit",
			"x-bifrost-latency-ms", "x-bifrost-converted-request-type", "x-bifrost-error-type", "x-bifrost-retry-after-ms",
		} {
			if !slices.Contains(exposed, name) {
				t.Errorf("origin %s: Access-Control-Expose-Headers %q does not list %s", origin, exposed, name)
			}
		}
	}

	blocked := &fasthttp.RequestCtx{}
	blocked.Request.Header.Set("Origin", "https://malicious.com")
	handler(blocked)
	if got := blocked.Response.Header.Peek("Access-Control-Expose-Headers"); len(got) != 0 {
		t.Errorf("a non-allowed origin must not get Access-Control-Expose-Headers, got %q", got)
	}
}

// TestCorsMiddleware_ConfiguredOrigins tests that configured allowed origins work
func TestCorsMiddleware_ConfiguredOrigins(t *testing.T) {
	allowedOrigin := "https://example.com"
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{allowedOrigin},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Origin", allowedOrigin)

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check CORS headers are set
	if string(ctx.Response.Header.Peek("Access-Control-Allow-Origin")) != allowedOrigin {
		t.Errorf("Expected Access-Control-Allow-Origin to be %s, got %s", allowedOrigin, string(ctx.Response.Header.Peek("Access-Control-Allow-Origin")))
	}

	// Check next handler was called
	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// TestCorsMiddleware_NonAllowedOrigins tests that non-allowed origins don't get CORS headers
func TestCorsMiddleware_NonAllowedOrigins(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"https://allowed.com"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Origin", "https://malicious.com")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check CORS headers are NOT set
	if len(ctx.Response.Header.Peek("Access-Control-Allow-Origin")) != 0 {
		t.Error("Access-Control-Allow-Origin header should not be set for non-allowed origin")
	}

	// Check next handler was still called for non-OPTIONS requests
	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// TestCorsMiddleware_PreflightAllowedOrigin tests OPTIONS preflight requests for allowed origins
// TestCorsMiddleware_PreflightAllowsSetupTokenHeader pins that the dashboard's
// X-Bifrost-Setup-Token header passes a cross-origin preflight with no allowed_headers
// configured. allowed_origins "*" only governs the origin check; without the header in the
// default list, every locked-dashboard call from a separate UI origin fails CORS.
func TestCorsMiddleware_PreflightAllowsSetupTokenHeader(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, origins := range [][]string{{"*"}, {"https://dash.example.com"}} {
		t.Run(strings.Join(origins, ","), func(t *testing.T) {
			config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{AllowedOrigins: origins}})
			for _, origin := range []string{"http://localhost:3000", "https://dash.example.com"} {
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.Header.SetMethod("OPTIONS")
				ctx.Request.Header.Set("Origin", origin)
				ctx.Request.Header.Set("Access-Control-Request-Headers", "content-type, x-bifrost-setup-token")
				NewCorsMiddleware(config).Middleware()(func(ctx *fasthttp.RequestCtx) {})(ctx)
				if ctx.Response.StatusCode() != fasthttp.StatusOK {
					t.Fatalf("%s: preflight status = %d", origin, ctx.Response.StatusCode())
				}
				allowHeaders := strings.ToLower(string(ctx.Response.Header.Peek("Access-Control-Allow-Headers")))
				if !strings.Contains(allowHeaders, "x-bifrost-setup-token") {
					t.Errorf("%s: Access-Control-Allow-Headers %q must include X-Bifrost-Setup-Token", origin, allowHeaders)
				}
			}
		})
	}
}

// Browser MCP clients send the Streamable HTTP headers on every request after initialize, and on
// every 2026-07-28 request; a preflight that leaves any out blocks the request in the browser.
func TestCorsMiddleware_PreflightAllowsMCPTransportHeaders(t *testing.T) {
	SetLogger(&mockLogger{})
	requested := []string{"content-type", "mcp-protocol-version", "mcp-session-id", "mcp-method", "mcp-name", "last-event-id", "mcp-param-region"}
	for _, origins := range [][]string{{"*"}, {"https://inspector.example.com"}} {
		t.Run(strings.Join(origins, ","), func(t *testing.T) {
			config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{AllowedOrigins: origins}})
			for _, origin := range []string{"http://localhost:6274", "https://inspector.example.com"} {
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.Header.SetMethod("OPTIONS")
				ctx.Request.Header.Set("Origin", origin)
				ctx.Request.Header.Set("Access-Control-Request-Headers", strings.Join(requested, ", "))
				NewCorsMiddleware(config).Middleware()(func(ctx *fasthttp.RequestCtx) {})(ctx)
				assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), origin)
				allowed := strings.Split(strings.ToLower(string(ctx.Response.Header.Peek("Access-Control-Allow-Headers"))), ", ")
				for _, header := range requested {
					assert.Contains(t, allowed, header, "%s: Access-Control-Allow-Headers", origin)
				}
				exposed := strings.Split(strings.ToLower(string(ctx.Response.Header.Peek("Access-Control-Expose-Headers"))), ", ")
				assert.Contains(t, exposed, "mcp-session-id", "%s: initialize's session id must be readable", origin)
			}
		})
	}
}

func TestCorsMiddleware_PreflightAllowedOrigin(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"https://example.com"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("OPTIONS")
	ctx.Request.Header.Set("Origin", "https://example.com")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check status code is 200 OK
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Errorf("Expected status code %d for allowed origin preflight, got %d", fasthttp.StatusOK, ctx.Response.StatusCode())
	}

	// Check CORS headers are set
	if string(ctx.Response.Header.Peek("Access-Control-Allow-Origin")) != "https://example.com" {
		t.Error("Access-Control-Allow-Origin header not set correctly for allowed origin preflight")
	}

	// Check next handler was NOT called for OPTIONS requests
	if nextCalled {
		t.Error("Next handler should not be called for OPTIONS preflight requests")
	}
}

// TestCorsMiddleware_PreflightNonAllowedOrigin tests OPTIONS preflight requests for non-allowed origins
func TestCorsMiddleware_PreflightNonAllowedOrigin(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"https://allowed.com"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("OPTIONS")
	ctx.Request.Header.Set("Origin", "https://malicious.com")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check status code is 403 Forbidden
	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Errorf("Expected status code %d for non-allowed origin preflight, got %d", fasthttp.StatusForbidden, ctx.Response.StatusCode())
	}

	// Check CORS headers are NOT set
	if len(ctx.Response.Header.Peek("Access-Control-Allow-Origin")) != 0 {
		t.Error("Access-Control-Allow-Origin header should not be set for non-allowed origin preflight")
	}

	// Check next handler was NOT called for OPTIONS requests
	if nextCalled {
		t.Error("Next handler should not be called for OPTIONS preflight requests")
	}
}

// TestCorsMiddleware_PreflightLocalhost tests OPTIONS preflight requests for localhost
func TestCorsMiddleware_PreflightLocalhost(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("OPTIONS")
	ctx.Request.Header.Set("Origin", "http://localhost:3000")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check status code is 200 OK
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Errorf("Expected status code %d for localhost preflight, got %d", fasthttp.StatusOK, ctx.Response.StatusCode())
	}

	// Check CORS headers are set
	if string(ctx.Response.Header.Peek("Access-Control-Allow-Origin")) != "http://localhost:3000" {
		t.Error("Access-Control-Allow-Origin header not set correctly for localhost preflight")
	}

	// Check next handler was NOT called for OPTIONS requests
	if nextCalled {
		t.Error("Next handler should not be called for OPTIONS preflight requests")
	}
}

// TestCorsMiddleware_NoOriginHeader tests behavior when no Origin header is present
func TestCorsMiddleware_NoOriginHeader(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{},
	}})

	ctx := &fasthttp.RequestCtx{}
	// No Origin header set

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check CORS headers are NOT set when no origin is present
	if len(ctx.Response.Header.Peek("Access-Control-Allow-Origin")) != 0 {
		t.Error("Access-Control-Allow-Origin header should not be set when no Origin header is present")
	}

	// Check next handler was called
	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// Testlib.ChainMiddlewares_NoMiddlewares tests chaining with no middlewares
func TestChainMiddlewares_NoMiddlewares(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	handlerCalled := false

	handler := func(ctx *fasthttp.RequestCtx) {
		handlerCalled = true
	}

	chained := lib.ChainMiddlewares(handler)
	chained(ctx)

	if !handlerCalled {
		t.Error("Handler was not called when no middlewares are present")
	}
}

// Testlib.ChainMiddlewares_SingleMiddleware tests chaining with a single middleware
func TestChainMiddlewares_SingleMiddleware(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	middlewareCalled := false
	handlerCalled := false

	middleware := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			middlewareCalled = true
			next(ctx)
		}
	})

	handler := func(ctx *fasthttp.RequestCtx) {
		handlerCalled = true
	}

	chained := lib.ChainMiddlewares(handler, middleware)
	chained(ctx)

	if !middlewareCalled {
		t.Error("Middleware was not called")
	}
	if !handlerCalled {
		t.Error("Handler was not called")
	}
}

// Testlib.ChainMiddlewares_MultipleMiddlewares tests chaining with multiple middlewares
func TestChainMiddlewares_MultipleMiddlewares(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	executionOrder := []int{}

	middleware1 := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			executionOrder = append(executionOrder, 1)
			next(ctx)
		}
	})

	middleware2 := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			executionOrder = append(executionOrder, 2)
			next(ctx)
		}
	})

	middleware3 := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			executionOrder = append(executionOrder, 3)
			next(ctx)
		}
	})

	handler := func(ctx *fasthttp.RequestCtx) {
		executionOrder = append(executionOrder, 4)
	}

	chained := lib.ChainMiddlewares(handler, middleware1, middleware2, middleware3)
	chained(ctx)

	// Check execution order: middlewares should execute in order, then handler
	expectedOrder := []int{1, 2, 3, 4}
	if len(executionOrder) != len(expectedOrder) {
		t.Errorf("Expected %d function calls, got %d", len(expectedOrder), len(executionOrder))
	}

	for i, expected := range expectedOrder {
		if i >= len(executionOrder) || executionOrder[i] != expected {
			t.Errorf("Expected execution order %v, got %v", expectedOrder, executionOrder)
			break
		}
	}
}

// Testlib.ChainMiddlewares_MiddlewareCanModifyContext tests that middlewares can modify the context
func TestChainMiddlewares_MiddlewareCanModifyContext(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}

	middleware := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			ctx.SetUserValue("test-key", "test-value")
			next(ctx)
		}
	})

	handler := func(ctx *fasthttp.RequestCtx) {
		value := ctx.UserValue("test-key")
		if value == nil {
			t.Error("Handler did not receive modified context from middleware")
		} else if value.(string) != "test-value" {
			t.Errorf("Expected user value to be 'test-value', got '%s'", value.(string))
		}
	}

	chained := lib.ChainMiddlewares(handler, middleware)
	chained(ctx)
}

// TestRecoveryMiddleware_RecoversFromPanic proves a panicking handler no longer
// takes down the process: the request is answered with a 500 instead of
// unwinding past RecoveryMiddleware.
func TestRecoveryMiddleware_RecoversFromPanic(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := &fasthttp.RequestCtx{}

	handler := func(ctx *fasthttp.RequestCtx) {
		values := []int{1, 2, 3}
		_ = values[10] // out-of-bounds access, mirrors an unguarded slice index in request-derived parsing
	}

	wrapped := RecoveryMiddleware(newRecoveryTestCors(t))(handler)

	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panic escaped RecoveryMiddleware: %v", r)
			}
		}()
		wrapped(ctx)
	}()

	if ctx.Response.StatusCode() != fasthttp.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	}
}

// TestRecoveryMiddleware_DoesNotLogPanicValue asserts the recovery log never echoes
// an arbitrary panic value, which can wrap request content or secrets, while still
// keeping runtime error messages, which are runtime-generated and carry no request data.
func TestRecoveryMiddleware_DoesNotLogPanicValue(t *testing.T) {
	capLogger := &captureLogger{}
	SetLogger(capLogger)
	defer SetLogger(&mockLogger{})

	secretPanic := func(*fasthttp.RequestCtx) { panic(errors.New("upstream rejected key sk-secret-123")) }
	RecoveryMiddleware(newRecoveryTestCors(t))(secretPanic)(&fasthttp.RequestCtx{})

	if len(capLogger.errors) != 1 {
		t.Fatalf("error logs = %d, want 1", len(capLogger.errors))
	}
	if strings.Contains(capLogger.errors[0], "sk-secret-123") {
		t.Errorf("recovery log leaked the panic value: %q", capLogger.errors[0])
	}
	if !strings.Contains(capLogger.errors[0], "*errors.errorString") {
		t.Errorf("recovery log = %q, want the panic value type *errors.errorString", capLogger.errors[0])
	}

	runtimePanic := func(*fasthttp.RequestCtx) {
		values := []int{1, 2, 3}
		idx := 10
		_ = values[idx]
	}
	RecoveryMiddleware(newRecoveryTestCors(t))(runtimePanic)(&fasthttp.RequestCtx{})

	if len(capLogger.errors) != 2 {
		t.Fatalf("error logs = %d, want 2", len(capLogger.errors))
	}
	if !strings.Contains(capLogger.errors[1], "index out of range [10] with length 3") {
		t.Errorf("recovery log = %q, want the runtime error message kept", capLogger.errors[1])
	}
}

// TestRecoverWebSocketSession_RecoversAndRedactsPanic pins the helper every WebSocket
// upgrade callback defers: a panic on the hijacked session goroutine is swallowed (so the
// process keeps serving), logged once, and never logged with the panic value itself.
func TestRecoverWebSocketSession_RecoversAndRedactsPanic(t *testing.T) {
	capLogger := &captureLogger{}
	SetLogger(capLogger)
	defer SetLogger(&mockLogger{})

	session := func() {
		defer recoverWebSocketSession(nil)
		panic(errors.New("upstream rejected key sk-secret-456"))
	}
	session() // must return normally

	if len(capLogger.errors) != 1 {
		t.Fatalf("error logs = %d, want 1", len(capLogger.errors))
	}
	if strings.Contains(capLogger.errors[0], "sk-secret-456") {
		t.Errorf("websocket recovery log leaked the panic value: %q", capLogger.errors[0])
	}
	if !strings.Contains(capLogger.errors[0], "websocket session") || !strings.Contains(capLogger.errors[0], "*errors.errorString") {
		t.Errorf("websocket recovery log = %q, want the session marker and the panic value type", capLogger.errors[0])
	}

	quiet := func() {
		defer recoverWebSocketSession(nil)
	}
	quiet()
	if len(capLogger.errors) != 1 {
		t.Fatalf("error logs after a non-panicking session = %d, want 1", len(capLogger.errors))
	}

	// A runtime.Error is summarized by type alone on the WebSocket paths too: its text can carry
	// whatever a plugin put in it.
	runtimeSession := func() {
		defer recoverWebSocketSession(nil)
		panic(secretRuntimeError{})
	}
	runtimeSession()
	if len(capLogger.errors) != 2 {
		t.Fatalf("error logs = %d, want 2", len(capLogger.errors))
	}
	if strings.Contains(capLogger.errors[1], "sk-secret-789") {
		t.Errorf("websocket recovery log leaked a runtime.Error's text: %q", capLogger.errors[1])
	}
	err := runWebSocketRelay(nil, func() error { panic(secretRuntimeError{}) })
	if err == nil || strings.Contains(err.Error(), "sk-secret-789") {
		t.Errorf("relay error leaked a runtime.Error's text: %v", err)
	}
}

// secretRuntimeError is a runtime.Error whose text carries something that must not be echoed.
type secretRuntimeError struct{}

func (secretRuntimeError) Error() string { return "index out of range for key sk-secret-789" }
func (secretRuntimeError) RuntimeError() {}

// TestRecoveryMiddleware_PassesThroughNormalRequests confirms the middleware is
// a no-op for handlers that don't panic.
func TestRecoveryMiddleware_PassesThroughNormalRequests(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := &fasthttp.RequestCtx{}
	handlerCalled := false

	handler := func(ctx *fasthttp.RequestCtx) {
		handlerCalled = true
		ctx.SetStatusCode(fasthttp.StatusOK)
	}

	wrapped := RecoveryMiddleware(newRecoveryTestCors(t))(handler)
	wrapped(ctx)

	if !handlerCalled {
		t.Error("handler was not called")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Errorf("expected status %d, got %d", fasthttp.StatusOK, ctx.Response.StatusCode())
	}
}

// newRecoveryTestCors returns a CorsMiddleware with default config (localhost
// origins allowed) for RecoveryMiddleware tests.
func newRecoveryTestCors(t testing.TB) *CorsMiddleware {
	return NewCorsMiddleware(libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}))
}

// TestRecoveryMiddleware_KeepsOuterHeadersAndLogsStatus runs a panic through the
// production server-level chain (ServerRootHandler). The 500 must still
// carry the security and CORS headers the outer middlewares set before the
// panic, and the CORS access log must record 500, not the default 200.
func TestRecoveryMiddleware_KeepsOuterHeadersAndLogsStatus(t *testing.T) {
	capLogger := &captureLogger{}
	SetLogger(capLogger)
	defer SetLogger(&mockLogger{})

	cors := newRecoveryTestCors(t)
	panicking := func(ctx *fasthttp.RequestCtx) {
		ctx.Response.Header.Set("X-Handler-Partial", "stale")
		panic("boom")
	}
	handler := ServerRootHandler(cors, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), panicking)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/chat/completions")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Origin", "http://localhost:3000")
	handler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", ctx.Response.StatusCode(), fasthttp.StatusInternalServerError)
	}
	if got := string(ctx.Response.Header.Peek("X-Frame-Options")); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	if got := string(ctx.Response.Header.Peek("Access-Control-Allow-Origin")); got != "http://localhost:3000" {
		t.Errorf("Access-Control-Allow-Origin = %q, want http://localhost:3000", got)
	}
	if got := string(ctx.Response.Header.Peek("X-Handler-Partial")); got != "" {
		t.Errorf("X-Handler-Partial = %q, want partial handler headers dropped", got)
	}
	if got := string(ctx.Response.Header.Peek("x-bifrost-trace-id")); got != "" {
		t.Errorf("x-bifrost-trace-id = %q, want none when Tracing did not run", got)
	}
	if len(capLogger.events) != 1 {
		t.Fatalf("access log events = %d, want 1", len(capLogger.events))
	}
	if got := capLogger.events[0].intFields["http.status_code"]; got != fasthttp.StatusInternalServerError {
		t.Errorf("access log http.status_code = %d, want %d", got, fasthttp.StatusInternalServerError)
	}
}

// TestRecoveryMiddleware_TracingRecordsPanicAsError runs a panic through the
// production stack: ServerRootHandler around the inference-route outer chain
// (InferenceOuterMiddlewares). The root span must end as an
// error with http.status_code 500, not be exported as a successful request.
func TestRecoveryMiddleware_TracingRecordsPanicAsError(t *testing.T) {
	SetLogger(&mockLogger{})

	store := tracing.NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := tracing.NewTracer(store, nil, nil)
	defer tracer.Stop()
	plugin := &captureTracePlugin{done: make(chan struct{})}
	tm := NewTracingMiddleware(tracer)
	tm.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)

	panicking := func(*fasthttp.RequestCtx) { panic("boom") }
	cors := newRecoveryTestCors(t)
	route := lib.ChainMiddlewares(panicking, InferenceOuterMiddlewares(tm, cors)...)
	handler := ServerRootHandler(cors, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), route)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/chat/completions")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("x-request-id", "req-panic-1")
	handler(ctx)

	// The 500 must still carry the correlation IDs so the caller can find the trace.
	if got := string(ctx.Response.Header.Peek("x-request-id")); got != "req-panic-1" {
		t.Errorf("x-request-id = %q, want req-panic-1", got)
	}
	if got := string(ctx.Response.Header.Peek("x-bifrost-request-id")); got != "req-panic-1" {
		t.Errorf("x-bifrost-request-id = %q, want req-panic-1", got)
	}
	if got := string(ctx.Response.Header.Peek("x-bifrost-trace-id")); got == "" {
		t.Error("expected x-bifrost-trace-id on the recovered 500")
	}

	select {
	case <-plugin.done:
		if plugin.rootStatus != schemas.SpanStatusError {
			t.Errorf("root span status = %v, want %v", plugin.rootStatus, schemas.SpanStatusError)
		}
		if plugin.rootStatusCode != fasthttp.StatusInternalServerError {
			t.Errorf("root span http.status_code = %v, want %d", plugin.rootStatusCode, fasthttp.StatusInternalServerError)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("trace was not flushed to the observability plugin")
	}
}

func TestIsInferenceWSEndpoint(t *testing.T) {
	paths := []string{
		"/v1/responses",
		"/v1/realtime",
		"/responses",
		"/realtime",
		"/openai/v1/responses",
		"/openai/responses",
		"/openai/openai/responses",
		"/openai/v1/realtime",
		"/openai/realtime",
		"/openai/openai/realtime",
		"/v1/audio/speech/stream",
		"/elevenlabs/v1/text-to-dialogue/stream-input",
		"/chatgpt_passthrough/backend-api/codex/responses",
	}

	for _, path := range paths {
		if !isInferenceWSEndpoint(path) {
			t.Fatalf("expected inference websocket path %s to be recognized", path)
		}
	}

	if isInferenceWSEndpoint("/api/ws") {
		t.Fatal("dashboard websocket path should not be treated as inference websocket")
	}
	if isInferenceWSEndpoint("/openai/chat/completions") {
		t.Fatal("non-websocket OpenAI path should not be treated as inference websocket")
	}
	if isInferenceWSEndpoint("/chatgpt_passthrough/backend-api/codex/models") {
		t.Fatal("the Codex model list is not a websocket path")
	}
}

func TestIsRealtimeTransportEndpoint(t *testing.T) {
	paths := []string{
		"/v1/realtime",
		"/realtime",
		"/openai/realtime",
		"/openai/v1/realtime",
		"/openai/openai/realtime",
		"/v1/realtime/calls",
		"/realtime/calls",
		"/openai/realtime/calls",
		"/openai/v1/realtime/calls",
		"/openai/openai/realtime/calls",
		"/genai/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent",
		"/elevenlabs/v1/speech-to-text/realtime",
	}

	for _, path := range paths {
		if !isRealtimeTransportEndpoint(path) {
			t.Fatalf("expected realtime transport path %s to be recognized", path)
		}
	}

	nonTransportPaths := []string{
		"/v1/realtime/client_secrets",
		"/openai/v1/realtime/client_secrets",
		"/v1/chat/completions",
	}

	for _, path := range nonTransportPaths {
		if isRealtimeTransportEndpoint(path) {
			t.Fatalf("did not expect non-transport path %s to be recognized", path)
		}
	}
}

// Testlib.ChainMiddlewares_ShortCircuit tests that when a middleware writes a response
// and does not call next, subsequent middlewares and handler do not execute.
func TestChainMiddlewares_ShortCircuit(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	executionOrder := []int{}

	// First middleware - writes response and short-circuits by not calling next
	middleware1 := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			executionOrder = append(executionOrder, 1)
			ctx.SetStatusCode(fasthttp.StatusUnauthorized)
			ctx.SetBodyString("Unauthorized")
			// Not calling next(ctx) to short-circuit
		}
	})

	// Second middleware - should NOT execute when middleware1 short-circuits
	middleware2 := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			executionOrder = append(executionOrder, 2)
			next(ctx)
		}
	})

	// Third middleware - should NOT execute when middleware1 short-circuits
	middleware3 := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			executionOrder = append(executionOrder, 3)
			next(ctx)
		}
	})

	// Handler - should NOT execute when middleware1 short-circuits
	handler := func(ctx *fasthttp.RequestCtx) {
		executionOrder = append(executionOrder, 4)
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBodyString("Success")
	}

	chained := lib.ChainMiddlewares(handler, middleware1, middleware2, middleware3)
	chained(ctx)

	// Verify only middleware1 executed
	expectedOrder := []int{1}
	if len(executionOrder) != len(expectedOrder) {
		t.Errorf("Expected %d function calls, got %d", len(expectedOrder), len(executionOrder))
	}

	for i, expected := range expectedOrder {
		if i >= len(executionOrder) || executionOrder[i] != expected {
			t.Errorf("Expected execution order %v, got %v", expectedOrder, executionOrder)
			break
		}
	}

	// The middleware's response should be preserved (not overwritten)
	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Errorf("Expected status code %d, got %d", fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	}
	if string(ctx.Response.Body()) != "Unauthorized" {
		t.Errorf("Expected body 'Unauthorized', got '%s'", string(ctx.Response.Body()))
	}
}

// Testlib.ChainMiddlewares_ShortCircuitMiddlePosition tests that middleware in the middle
// can short-circuit, preventing later middlewares and handler from executing.
func TestChainMiddlewares_ShortCircuitMiddlePosition(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	executionOrder := []int{}

	// First middleware - executes and calls next
	middleware1 := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			executionOrder = append(executionOrder, 1)
			next(ctx)
		}
	})

	// Second middleware - writes response and short-circuits
	middleware2 := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			executionOrder = append(executionOrder, 2)
			ctx.SetStatusCode(fasthttp.StatusUnauthorized)
			ctx.SetBodyString("Unauthorized")
			// Not calling next(ctx) to short-circuit
		}
	})

	// Third middleware - should NOT execute
	middleware3 := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			executionOrder = append(executionOrder, 3)
			next(ctx)
		}
	})

	// Handler - should NOT execute
	handler := func(ctx *fasthttp.RequestCtx) {
		executionOrder = append(executionOrder, 4)
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBodyString("Success")
	}

	chained := lib.ChainMiddlewares(handler, middleware1, middleware2, middleware3)
	chained(ctx)

	// Verify only middleware1 and middleware2 executed
	expectedOrder := []int{1, 2}
	if len(executionOrder) != len(expectedOrder) {
		t.Errorf("Expected %d function calls, got %d", len(expectedOrder), len(executionOrder))
	}

	for i, expected := range expectedOrder {
		if i >= len(executionOrder) || executionOrder[i] != expected {
			t.Errorf("Expected execution order %v, got %v", expectedOrder, executionOrder)
			break
		}
	}

	// The middleware2's response should be preserved
	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Errorf("Expected status code %d, got %d", fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	}
	if string(ctx.Response.Body()) != "Unauthorized" {
		t.Errorf("Expected body 'Unauthorized', got '%s'", string(ctx.Response.Body()))
	}
}

// TestAuthMiddleware_NilAuthConfig tests that auth middleware allows requests when auth config is nil
func TestAuthMiddleware_NilAuthConfig(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	// authConfig is nil by default (simulates app start with no auth config)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/some-endpoint")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := am.APIMiddleware()
	handler := middleware(next)
	handler(ctx)

	// When auth config is nil, requests should be allowed through
	if !nextCalled {
		t.Error("Next handler should be called when auth config is nil")
	}
}

// TestAuthMiddleware_DisabledAuthConfig tests that auth middleware allows requests when auth is disabled
func TestAuthMiddleware_DisabledAuthConfig(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("password"),
		IsEnabled:     false,
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/some-endpoint")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := am.APIMiddleware()
	handler := middleware(next)
	handler(ctx)

	// When auth is disabled, requests should be allowed through
	if !nextCalled {
		t.Error("Next handler should be called when auth is disabled")
	}
}

// TestAuthMiddleware_DisabledAuthConfig_CrossOrigin: while dashboard auth is disabled, a browser
// request from an origin the operator did not name is refused on management routes. Localhost
// origins, explicitly listed origins and domain patterns pass; the bare "*" default does not count.
// Requests without an Origin, whitelisted routes and inference routes are unaffected.
func TestAuthMiddleware_DisabledAuthConfig_CrossOrigin(t *testing.T) {
	SetLogger(&mockLogger{})

	run := func(am *AuthMiddleware, middleware schemas.BifrostHTTPMiddleware, path, origin string) (nextCalled bool, status int) {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(path)
		if origin != "" {
			ctx.Request.Header.Set("Origin", origin)
		}
		middleware(func(ctx *fasthttp.RequestCtx) { nextCalled = true })(ctx)
		return nextCalled, ctx.Response.StatusCode()
	}

	t.Run("auth config nil, default origins", func(t *testing.T) {
		am := &AuthMiddleware{}
		api := am.APIMiddleware()

		called, _ := run(am, api, "/api/providers", "")
		assert.True(t, called, "no Origin header: CLI/SDK callers are unaffected")
		called, _ = run(am, api, "/api/providers", "http://localhost:3000")
		assert.True(t, called, "localhost origins are always allowed")
		called, _ = run(am, api, "/api/providers", "http://[::1]:3000")
		assert.True(t, called)
		called, status := run(am, api, "/api/providers", "https://evil.example")
		assert.False(t, called, "an unlisted origin must not reach the open management API")
		assert.Equal(t, fasthttp.StatusForbidden, status)
		called, _ = run(am, api, "/health", "https://evil.example")
		assert.True(t, called, "whitelisted routes keep today's behaviour")
		called, _ = run(am, am.InferenceMiddleware(), "/v1/chat/completions", "https://evil.example")
		assert.True(t, called, "inference routes are governed by the governance plugin, not by this check")
	})

	t.Run("auth disabled, configured origins", func(t *testing.T) {
		am := &AuthMiddleware{}
		am.UpdateAuthConfig(&configstore.AuthConfig{
			AdminUserName: schemas.NewSecretVar("admin"),
			AdminPassword: schemas.NewSecretVar("password"),
			IsEnabled:     false,
		})
		api := am.APIMiddleware()

		am.UpdateAllowedOrigins([]string{"*"})
		called, status := run(am, api, "/api/providers", "https://evil.example")
		assert.False(t, called, "the bare wildcard does not name an origin")
		assert.Equal(t, fasthttp.StatusForbidden, status)

		am.UpdateAllowedOrigins([]string{"https://app.example.com", "https://*.corp.example"})
		called, _ = run(am, api, "/api/providers", "https://app.example.com")
		assert.True(t, called, "an explicitly listed origin passes")
		called, _ = run(am, api, "/api/providers", "https://tools.corp.example")
		assert.True(t, called, "a domain pattern names the origin")
		called, status = run(am, api, "/api/providers", "https://app.example.com.evil.example")
		assert.False(t, called)
		assert.Equal(t, fasthttp.StatusForbidden, status)

		// The dashboard served from a non-localhost address sends its own Origin on writes;
		// a same-origin request (Origin host:port equals Host) is not cross-origin.
		sameOrigin := &fasthttp.RequestCtx{}
		sameOrigin.Request.SetRequestURI("/api/config")
		sameOrigin.Request.Header.SetMethod(fasthttp.MethodPut)
		sameOrigin.Request.Header.SetHost("10.0.0.5:8080")
		sameOrigin.Request.Header.Set("Origin", "http://10.0.0.5:8080")
		sameOriginCalled := false
		api(func(*fasthttp.RequestCtx) { sameOriginCalled = true })(sameOrigin)
		assert.True(t, sameOriginCalled, "the dashboard's own same-origin write must not be refused (status %d)", sameOrigin.Response.StatusCode())

		defaultPort := &fasthttp.RequestCtx{}
		defaultPort.Request.SetRequestURI("/api/config")
		defaultPort.Request.Header.SetHost("bifrost.internal:443")
		defaultPort.Request.Header.Set("Origin", "https://bifrost.internal")
		defaultPortCalled := false
		api(func(*fasthttp.RequestCtx) { defaultPortCalled = true })(defaultPort)
		assert.True(t, defaultPortCalled, "an explicit default port in Host is the same origin")

		crossHost := &fasthttp.RequestCtx{}
		crossHost.Request.SetRequestURI("/api/config")
		crossHost.Request.Header.SetHost("10.0.0.5:8080")
		crossHost.Request.Header.Set("Origin", "http://10.0.0.5:9090")
		crossHostCalled := false
		api(func(*fasthttp.RequestCtx) { crossHostCalled = true })(crossHost)
		assert.False(t, crossHostCalled, "a different port is a different origin")
		assert.Equal(t, fasthttp.StatusForbidden, crossHost.Response.StatusCode())

		// Operator-configured whitelisted routes are exempt like the system ones.
		am.UpdateWhitelistedRoutes([]string{"/api/public/*"})
		called, _ = run(am, api, "/api/public/status", "https://evil.example")
		assert.True(t, called)
	})

	// Without a config store there is no auth middleware at all; the bypass middleware the server
	// installs instead applies the same rule, since the API is just as open there.
	t.Run("no config store, auth bypassed", func(t *testing.T) {
		am := &AuthMiddleware{}
		bypassed := AuthBypassedMiddleware([]string{"*"}, nil)

		called, _ := run(am, bypassed, "/api/logs", "")
		assert.True(t, called, "no Origin header: CLI/SDK callers are unaffected")
		called, _ = run(am, bypassed, "/api/logs", "http://localhost:3000")
		assert.True(t, called, "localhost origins are always allowed")
		called, status := run(am, bypassed, "/api/logs", "https://evil.example")
		assert.False(t, called, "an unlisted origin must not reach the open management API without a config store either")
		assert.Equal(t, fasthttp.StatusForbidden, status)
		called, _ = run(am, bypassed, "/health", "https://evil.example")
		assert.True(t, called, "whitelisted routes keep today's behaviour")

		listed := AuthBypassedMiddleware([]string{"https://app.example.com", "https://*.corp.example"}, []string{"/api/public/*"})
		called, _ = run(am, listed, "/api/logs", "https://app.example.com")
		assert.True(t, called, "an explicitly listed origin passes")
		called, _ = run(am, listed, "/api/logs", "https://tools.corp.example")
		assert.True(t, called, "a domain pattern names the origin")
		called, status = run(am, listed, "/api/logs", "https://app.example.com.evil.example")
		assert.False(t, called)
		assert.Equal(t, fasthttp.StatusForbidden, status)
		called, _ = run(am, listed, "/api/public/status", "https://evil.example")
		assert.True(t, called, "operator-configured whitelisted routes are exempt")

		sameOrigin := &fasthttp.RequestCtx{}
		sameOrigin.Request.SetRequestURI("/api/config")
		sameOrigin.Request.Header.SetMethod(fasthttp.MethodPut)
		sameOrigin.Request.Header.SetHost("10.0.0.5:8080")
		sameOrigin.Request.Header.Set("Origin", "http://10.0.0.5:8080")
		sameOriginCalled := false
		bypassed(func(*fasthttp.RequestCtx) { sameOriginCalled = true })(sameOrigin)
		assert.True(t, sameOriginCalled, "the dashboard's own same-origin write must not be refused (status %d)", sameOrigin.Response.StatusCode())

		// A refused request is never marked as the local admin.
		refused := &fasthttp.RequestCtx{}
		refused.Request.SetRequestURI("/api/logs")
		refused.Request.Header.Set("Origin", "https://evil.example")
		bypassed(func(*fasthttp.RequestCtx) {})(refused)
		assert.Nil(t, refused.UserValue(schemas.IsLocalAdminContextKey))
		assert.Nil(t, refused.UserValue(schemas.BifrostContextKeyAuthBypassed))
	})
}

// TestAuthMiddleware_EnabledAuthConfig_NoAuth tests that auth middleware blocks unauthenticated requests
func TestAuthMiddleware_EnabledAuthConfig_NoAuth(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/some-endpoint")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := am.APIMiddleware()
	handler := middleware(next)
	handler(ctx)

	// When auth is enabled and no auth header is provided, request should be blocked
	if nextCalled {
		t.Error("Next handler should NOT be called when auth is enabled and no credentials provided")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Errorf("Expected status code %d, got %d", fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	}
}

func TestAuthMiddleware_SkillsPublicServeManagementSplit(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})

	t.Run("serve routes bypass auth", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/api/skills/serve/my-skill.git/info/refs?service=git-upload-pack")

		nextCalled := false
		handler := am.APIMiddleware()(func(ctx *fasthttp.RequestCtx) {
			nextCalled = true
		})
		handler(ctx)

		if !nextCalled {
			t.Fatal("expected public skills serving route to bypass auth")
		}
	})

	t.Run("management routes require auth", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/api/skills")

		nextCalled := false
		handler := am.APIMiddleware()(func(ctx *fasthttp.RequestCtx) {
			nextCalled = true
		})
		handler(ctx)

		if nextCalled {
			t.Fatal("expected skills management route to require auth")
		}
		if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
			t.Fatalf("expected %d, got %d", fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
		}
	})
}

// TestAuthMiddleware_EncodedTraversalDoesNotBypassAuth exercises the same raw-path
// router dispatch as production. Authorization must never use the decoded path
// to whitelist a request dispatched to a protected parameterized handler.
func TestAuthMiddleware_EncodedTraversalDoesNotBypassAuth(t *testing.T) {
	am := newTraversalAuthMiddleware()
	cases := []struct {
		name, method, route, uri string
		status                   int
	}{
		{"provider update", "PUT", "/api/providers/{provider}", "/api/providers/..%2Fskills%2Fserve%2Fmalicious", 401},
		{"provider key creation", "POST", "/api/providers/{provider}/keys", "/api/providers/..%2Fskills%2Fserve%2Fmalicious/keys", 401},
		{"provider deletion", "DELETE", "/api/providers/{provider}", "/api/providers/..%2Fskills%2Fserve%2Fmalicious", 401},
		{"plugin dev prefix", "PUT", "/api/plugins/{name}", "/api/plugins/..%2Fdev%2Fmalicious", 401},
		{"lowercase slash", "PUT", "/api/providers/{provider}", "/api/providers/..%2fskills%2fserve%2fmalicious", 401},
		{"encoded dots", "PUT", "/api/providers/{provider}", "/api/providers/%2e%2e%2Fskills%2Fserve%2Fmalicious", 401},
		{"double encoding", "PUT", "/api/providers/{provider}", "/api/providers/%252e%252e%252Fskills%252Fserve%252Fmalicious", 401},
		{"query string", "PUT", "/api/providers/{provider}", "/api/providers/..%2Fskills%2Fserve%2Fmalicious?source=test", 401},
		{"public skills", "GET", "/api/skills/serve/{path:*}", "/api/skills/serve/my-skill.git/info/refs?service=git-upload-pack", 204},
		{"public dev", "GET", "/api/dev/pprof/{profile}", "/api/dev/pprof/goroutine", 204},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertTraversalAuthRoute(t, am, tc.method, tc.route, tc.uri, "", tc.status)
		})
	}
}

// traversalTokenStore only implements the lookup used by the real token service.
// An embedded interface makes any unexpected store access fail loudly.
type traversalTokenStore struct {
	configstore.ConfigStore
	row tables.TempToken
}

func (s *traversalTokenStore) GetTempTokenByHash(_ context.Context, hash string) (*tables.TempToken, error) {
	if hash != s.row.TokenHash {
		return nil, nil
	}
	row := s.row
	return &row, nil
}

func newTraversalAuthMiddleware() *AuthMiddleware {
	SetLogger(&mockLogger{})
	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})
	return am
}

// Record router selection separately from the protected handler: a 404 caused
// by a malformed fixture must not be mistaken for successful auth enforcement.
func assertTraversalAuthRoute(t *testing.T, am *AuthMiddleware, method, route, uri, token string, status int) {
	t.Helper()
	matched, reached := false, false
	r := router.New()
	protected := am.APIMiddleware()(func(ctx *fasthttp.RequestCtx) {
		reached = true
		ctx.SetStatusCode(fasthttp.StatusNoContent)
	})
	r.Handle(method, route, func(ctx *fasthttp.RequestCtx) {
		matched = true
		protected(ctx)
	})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(uri)
	if token != "" {
		ctx.Request.Header.Set("X-Bifrost-Temp-Token", token)
	}
	r.Handler(ctx)
	if !matched {
		t.Fatalf("fixture did not match route %s %s: %q", method, route, uri)
	}
	if got := ctx.Response.StatusCode(); got != status {
		t.Fatalf("%s %s: expected status %d, got %d (handler reached=%v)", method, uri, status, got, reached)
	}
	if wantReached := status == fasthttp.StatusNoContent; reached != wantReached {
		t.Fatalf("%s %s: handler reached=%v, want %v", method, uri, reached, wantReached)
	}
	if reached && token != "" {
		if ctx.UserValue(schemas.BifrostContextKeyTempTokenScope) == nil || ctx.UserValue(schemas.BifrostContextKeyTempTokenResourceID) == nil {
			t.Fatal("successful token auth must attach the validated scope and resource ID")
		}
	}
}

func TestAuthMiddleware_TempTokenEncodedTraversal(t *testing.T) {
	const token = "test-scoped-token"
	const flowID = "flow-123"
	for _, scope := range []temptoken.Scope{mcpAuthScope, mcpHeadersAuthScope, oauth2ConsentScope} {
		t.Run(scope.Name, func(t *testing.T) {
			store := &traversalTokenStore{row: tables.TempToken{
				ID: "token-123", TokenHash: encrypt.HashSHA256(token),
				Scope: scope.Name, ResourceID: flowID, ExpiresAt: time.Now().Add(time.Hour),
			}}
			am := newTraversalAuthMiddleware()
			am.tempTokensService = temptoken.NewService(store, temptoken.NewRegistry())
			if err := RegisterTempTokenScopes(am.tempTokensService); err != nil {
				t.Fatal(err)
			}
			am.UpdateTempTokenAuthEnabled(true)
			for _, allowed := range scope.AllowedRoutes {
				path := strings.ReplaceAll(allowed.Path, scope.ResourceIDInPath, flowID)
				t.Run(allowed.Method+" "+allowed.Path, func(t *testing.T) {
					t.Run("legitimate", func(t *testing.T) {
						assertTraversalAuthRoute(t, am, allowed.Method, allowed.Path, path+"?source=test", token, 204)
					})
					for _, target := range []string{"/api/providers/{provider}", "/api/plugins/{name}"} {
						for _, slash := range []string{"%2F", "%2f"} {
							for _, dots := range []string{"..", "%2e%2e"} {
								uri := target[:strings.Index(target, "{")] + dots + slash + strings.ReplaceAll(strings.TrimPrefix(path, "/api/"), "/", slash)
								t.Run(uri, func(t *testing.T) {
									assertTraversalAuthRoute(t, am, allowed.Method, target, uri, token, 401)
								})
							}
						}
					}
					t.Run("wrong resource", func(t *testing.T) {
						assertTraversalAuthRoute(t, am, allowed.Method, allowed.Path, strings.ReplaceAll(path, flowID, "other-flow"), token, 401)
					})
					t.Run("wrong method", func(t *testing.T) {
						assertTraversalAuthRoute(t, am, "POST", allowed.Path, path, token, 401)
					})
					t.Run("unknown token", func(t *testing.T) {
						assertTraversalAuthRoute(t, am, allowed.Method, allowed.Path, path, "unknown-token", 401)
					})
					t.Run("expired", func(t *testing.T) {
						expiresAt := store.row.ExpiresAt
						store.row.ExpiresAt = time.Now().Add(-time.Hour)
						defer func() { store.row.ExpiresAt = expiresAt }()
						assertTraversalAuthRoute(t, am, allowed.Method, allowed.Path, path, token, 401)
					})
					t.Run("disabled", func(t *testing.T) {
						am.UpdateTempTokenAuthEnabled(false)
						defer am.UpdateTempTokenAuthEnabled(true)
						assertTraversalAuthRoute(t, am, allowed.Method, allowed.Path, path, token, 401)
					})
				})
			}
		})
	}
}

// The two failure modes must stay distinguishable, and a caller that presented
// no token must learn nothing about whether the feature is on.
func TestAuthMiddleware_TempTokenUnauthorizedCodes(t *testing.T) {
	const token = "test-scoped-token"
	const flowID = "flow-123"
	route := oauth2ConsentScope.AllowedRoutes[0]
	path := strings.ReplaceAll(route.Path, oauth2ConsentScope.ResourceIDInPath, flowID)

	for _, tc := range []struct {
		name     string
		enabled  bool
		token    string
		wantCode string
	}{
		{"feature disabled", false, token, TempTokenAuthDisabledCode},
		{"token rejected", true, "unknown-token", TempTokenRejectedCode},
		{"no token stays opaque", false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &traversalTokenStore{row: tables.TempToken{
				ID: "token-123", TokenHash: encrypt.HashSHA256(token),
				Scope: oauth2ConsentScope.Name, ResourceID: flowID, ExpiresAt: time.Now().Add(time.Hour),
			}}
			am := newTraversalAuthMiddleware()
			am.tempTokensService = temptoken.NewService(store, temptoken.NewRegistry())
			if err := RegisterTempTokenScopes(am.tempTokensService); err != nil {
				t.Fatal(err)
			}
			am.UpdateTempTokenAuthEnabled(tc.enabled)

			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(route.Method)
			ctx.Request.SetRequestURI(path)
			if tc.token != "" {
				ctx.Request.Header.Set("X-Bifrost-Temp-Token", tc.token)
			}
			am.APIMiddleware()(func(*fasthttp.RequestCtx) {
				t.Fatal("protected handler must not run")
			})(ctx)

			if got := ctx.Response.StatusCode(); got != fasthttp.StatusUnauthorized {
				t.Fatalf("expected 401, got %d", got)
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(ctx.Response.Body(), &body); err != nil {
				t.Fatalf("decode body %q: %v", ctx.Response.Body(), err)
			}
			if body.Error.Code != tc.wantCode {
				t.Fatalf("expected code %q, got %q", tc.wantCode, body.Error.Code)
			}
		})
	}
}

// TestAuthMiddleware_WhitelistedRoutes tests that whitelisted routes bypass auth
func TestAuthMiddleware_WhitelistedRoutes(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})

	whitelistedRoutes := []string{
		"/api/session/is-auth-enabled",
		"/api/session/login",
		// Logout is idempotent (clears the cookie, revokes the session if a
		// token is present) and must never 401, or a repeat logout cascades
		// into a redirect loop in the dashboard.
		"/api/session/logout",
		"/api/oauth/callback",
		// Client ID Metadata Document
		"/api/oauth/client-metadata.json",
		"/health",
	}

	for _, route := range whitelistedRoutes {
		t.Run(route, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(route)

			nextCalled := false
			bypassMarked := false
			next := func(ctx *fasthttp.RequestCtx) {
				nextCalled = true
				bypassMarked, _ = ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool)
			}

			middleware := am.APIMiddleware()
			handler := middleware(next)
			handler(ctx)

			if !nextCalled {
				t.Errorf("Next handler should be called for whitelisted route %s", route)
			}
			// A whitelisted request reaches its handler with no credential checked, so
			// handlers that gate on genuine auth (proxy config, dial targets) must see
			// it as bypassed rather than as an authenticated admin.
			if !bypassMarked {
				t.Errorf("whitelisted route %s must be marked auth-bypassed", route)
			}
		})
	}
}

// TestAuthMiddleware_APIMiddleware_DevPrefixDoesNotMatchDevices guards against the
// prefix-matching bug where the "/api/dev" whitelist prefix (intended for the dev pprof
// routes under "/api/dev/pprof") also matched "/api/devices", silently bypassing auth on
// the edge-control devices route. With the trailing-slash fix, "/api/dev/pprof" must still
// bypass auth while "/api/devices" must NOT.
func TestAuthMiddleware_APIMiddleware_DevPrefixDoesNotMatchDevices(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})

	cases := []struct {
		name           string
		uri            string
		wantNextCalled bool // true => route is whitelisted (auth bypassed)
	}{
		{name: "dev pprof is whitelisted", uri: "/api/dev/pprof", wantNextCalled: true},
		{name: "dev pprof subpath is whitelisted", uri: "/api/dev/pprof/goroutines", wantNextCalled: true},
		{name: "devices is NOT whitelisted", uri: "/api/devices?limit=25&offset=0", wantNextCalled: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(tc.uri)

			nextCalled := false
			next := func(ctx *fasthttp.RequestCtx) { nextCalled = true }

			am.APIMiddleware()(next)(ctx)

			if nextCalled != tc.wantNextCalled {
				t.Fatalf("route %q: nextCalled = %v, want %v (status %d)", tc.uri, nextCalled, tc.wantNextCalled, ctx.Response.StatusCode())
			}
			// A non-whitelisted route with no credentials must be rejected, not passed through.
			if !tc.wantNextCalled && ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
				t.Fatalf("route %q: expected 401 for unauthenticated non-whitelisted route, got %d", tc.uri, ctx.Response.StatusCode())
			}
		})
	}
}

func TestAuthMiddleware_InferenceMiddleware_RealtimeTransportBypassesAuth(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})
	routes := []string{
		"/v1/realtime",
		"/openai/v1/realtime",
		"/v1/realtime/calls?model=gpt-realtime",
		"/openai/v1/realtime/calls?model=gpt-realtime",
	}

	for _, route := range routes {
		t.Run(route, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(route)

			nextCalled := false
			next := func(ctx *fasthttp.RequestCtx) {
				nextCalled = true
			}

			handler := am.InferenceMiddleware()(next)
			handler(ctx)

			if !nextCalled {
				t.Fatalf("expected realtime transport route %s to bypass auth", route)
			}
		})
	}
}

// TestAuthMiddleware_InferenceMiddleware_DelegatesAuthToGovernance verifies that the
// inference middleware passes every inference request through — including realtime minting
// endpoints and credential-less requests — even with dashboard auth enabled. Inference
// authentication is owned by the governance plugin downstream (the authoritative VK
// validator), not by this dashboard-auth middleware. Re-introducing a credential check
// here would reject virtual-key callers and break inference auth, so the middleware must
// never short-circuit an inference request.
func TestAuthMiddleware_InferenceMiddleware_DelegatesAuthToGovernance(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})

	cases := []struct {
		name      string
		uri       string
		headerKey string
		headerVal string
	}{
		{name: "chat completion with virtual key", uri: "/v1/chat/completions", headerKey: "x-bf-vk", headerVal: "sk-bf-abc123"},
		{name: "chat completion without credentials", uri: "/v1/chat/completions"},
		{name: "realtime minting (client_secrets)", uri: "/v1/realtime/client_secrets"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(tc.uri)
			if tc.headerKey != "" {
				ctx.Request.Header.Set(tc.headerKey, tc.headerVal)
			}

			nextCalled := false
			next := func(ctx *fasthttp.RequestCtx) { nextCalled = true }

			am.InferenceMiddleware()(next)(ctx)

			if !nextCalled {
				t.Fatalf("expected inference request %q to pass the middleware (governance enforces auth downstream), got %d", tc.name, ctx.Response.StatusCode())
			}
		})
	}
}

// TestAuthMiddleware_APIMiddleware_VirtualKeyDoesNotBypass guards against the privilege-
// escalation loophole: a virtual key must never grant access to admin/dashboard routes.
func TestAuthMiddleware_APIMiddleware_VirtualKeyDoesNotBypass(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/config")
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-abc123")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) { nextCalled = true }

	am.APIMiddleware()(next)(ctx)

	if nextCalled {
		t.Fatal("virtual key must not bypass auth on admin/dashboard routes")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Fatalf("expected %d for admin route with VK, got %d", fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	}
}

// TestAuthMiddleware_UpdateAuthConfig_NilToEnabled tests updating auth config from nil to enabled
func TestAuthMiddleware_UpdateAuthConfig_NilToEnabled(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	// Initially auth config is nil

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/some-endpoint")

	// First request should pass (nil config)
	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := am.APIMiddleware()
	handler := middleware(next)
	handler(ctx)

	if !nextCalled {
		t.Error("First request should pass when auth config is nil")
	}

	// Now enable auth
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})

	// Second request should be blocked (auth enabled, no credentials)
	ctx2 := &fasthttp.RequestCtx{}
	ctx2.Request.SetRequestURI("/api/some-endpoint")

	nextCalled = false
	handler(ctx2)

	if nextCalled {
		t.Error("Second request should be blocked after auth is enabled")
	}
	if ctx2.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Errorf("Expected status code %d, got %d", fasthttp.StatusUnauthorized, ctx2.Response.StatusCode())
	}
}

// TestAuthMiddleware_BootstrapToken_NoAdminNoToken tests that CheckBootstrapToken fails
// closed when no admin account exists yet and no setup token was configured at boot (e.g.
// the operator hasn't set setup_token / BIFROST_SETUP_TOKEN) — the very first admin account
// cannot be created until the operator configures one.
func TestAuthMiddleware_BootstrapToken_NoAdminNoToken(t *testing.T) {
	am := &AuthMiddleware{}

	if am.CheckBootstrapToken("") {
		t.Error("CheckBootstrapToken should reject when no admin exists and no setup token is configured")
	}
	if am.CheckBootstrapToken("anything") {
		t.Error("CheckBootstrapToken should reject when no admin exists and no setup token is configured")
	}
}

// TestAuthMiddleware_BootstrapToken_AdminExists tests that CheckBootstrapToken allows any
// value through once an admin account already exists, regardless of bootstrapToken state.
func TestAuthMiddleware_BootstrapToken_AdminExists(t *testing.T) {
	am := &AuthMiddleware{}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("password"),
		IsEnabled:     true,
	})

	if !am.CheckBootstrapToken("") {
		t.Error("CheckBootstrapToken should allow through once an admin account exists")
	}
	if !am.CheckBootstrapToken("anything") {
		t.Error("CheckBootstrapToken should allow through once an admin account exists")
	}
}

// TestAuthMiddleware_BootstrapToken_ValidatesAndClears tests that once a bootstrap token is
// set (simulating InitAuthMiddleware booting with a configured setup token and no admin
// account yet), only the exact token validates, and creating the admin account — which sets
// authConfig, mirroring BifrostHTTPServer.UpdateAuthConfig — permanently reopens the gate.
func TestAuthMiddleware_BootstrapToken_ValidatesAndClears(t *testing.T) {
	am := &AuthMiddleware{}
	token := "test-bootstrap-token"
	am.bootstrapToken.Store(&token)

	if am.CheckBootstrapToken("") {
		t.Error("CheckBootstrapToken should reject an empty token once a bootstrap token is set")
	}
	if am.CheckBootstrapToken("wrong-token") {
		t.Error("CheckBootstrapToken should reject a mismatched token")
	}
	if !am.CheckBootstrapToken(token) {
		t.Error("CheckBootstrapToken should accept the exact bootstrap token")
	}

	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("password"),
		IsEnabled:     true,
	})
	am.ClearBootstrapToken()

	if !am.CheckBootstrapToken("wrong-token") {
		t.Error("CheckBootstrapToken should allow anything through once an admin account exists")
	}
}

// runOSSAPIChain runs a request through the OSS /api chain (SetupLockMiddleware then
// APIMiddleware, as wired in server.go) and reports whether the handler ran.
func runOSSAPIChain(am *AuthMiddleware, ctx *fasthttp.RequestCtx) bool {
	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) { nextCalled = true }
	am.SetupLockMiddleware()(am.APIMiddleware()(next))(ctx)
	return nextCalled
}

func newSetupLockedAuthMiddleware(setupToken string, authConfig *configstore.AuthConfig) *AuthMiddleware {
	am := &AuthMiddleware{}
	if setupToken != "" {
		am.setupToken.Store(&setupToken)
	}
	am.UpdateAuthConfig(authConfig)
	return am
}

// TestSetupLockMiddleware_LocksAPIWhileAuthInactive pins the OSS lockout: with no admin
// account, or an admin account with auth disabled, every non-public /api call needs the
// setup token (401 when missing, 403 when wrong or when none is configured).
func TestSetupLockMiddleware_LocksAPIWhileAuthInactive(t *testing.T) {
	SetLogger(&mockLogger{})
	disabled := &configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("password"),
		IsEnabled:     false,
	}
	states := map[string]*configstore.AuthConfig{"no admin": nil, "auth disabled": disabled}
	for name, authConfig := range states {
		t.Run(name, func(t *testing.T) {
			cases := []struct {
				name       string
				setupToken string
				header     string
				wantNext   bool
				wantStatus int
			}{
				{name: "missing header", setupToken: "s3cret", wantStatus: fasthttp.StatusUnauthorized},
				{name: "wrong header", setupToken: "s3cret", header: "nope", wantStatus: fasthttp.StatusForbidden},
				{name: "no token configured", header: "s3cret", wantStatus: fasthttp.StatusForbidden},
				{name: "correct header", setupToken: "s3cret", header: "s3cret", wantNext: true, wantStatus: fasthttp.StatusOK},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					am := newSetupLockedAuthMiddleware(tc.setupToken, authConfig)
					ctx := &fasthttp.RequestCtx{}
					ctx.Request.SetRequestURI("/api/providers")
					if tc.header != "" {
						ctx.Request.Header.Set(SetupTokenHeader, tc.header)
					}
					if got := runOSSAPIChain(am, ctx); got != tc.wantNext {
						t.Fatalf("next called = %v, want %v (status %d, body %s)", got, tc.wantNext, ctx.Response.StatusCode(), ctx.Response.Body())
					}
					if ctx.Response.StatusCode() != tc.wantStatus {
						t.Errorf("status = %d, want %d (body %s)", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
					}
					if tc.wantNext {
						if authed, _ := ctx.UserValue(schemas.BifrostContextKeySetupTokenAuthenticated).(bool); !authed {
							t.Error("setup-token request should be marked BifrostContextKeySetupTokenAuthenticated")
						}
						if admin, _ := ctx.UserValue(schemas.IsLocalAdminContextKey).(bool); !admin {
							t.Error("setup-token request should run as the local admin")
						}
						if bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool); bypassed {
							t.Error("setup-token request passed a credential check and must not be marked as an auth bypass")
						}
					}
				})
			}
		})
	}
}

// TestAPIMiddleware_BasicAdminCredentialsAreNotLocalAdmin pins that the admin's username and
// password sent as Basic authenticate the request without marking it the local admin, so
// admin-only handlers (Warp's settings, publishing notifications) and deployments that skip
// their access checks for the local admin still require a session or the Bearer form.
func TestAPIMiddleware_BasicAdminCredentialsAreNotLocalAdmin(t *testing.T) {
	SetLogger(&mockLogger{})
	hash, err := encrypt.Hash("password")
	if err != nil {
		t.Fatal(err)
	}
	am := newSetupLockedAuthMiddleware("", &configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar(hash),
		IsEnabled:     true,
	})
	encoded := base64.StdEncoding.EncodeToString([]byte("admin:password"))
	for _, header := range []string{"Basic " + encoded} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/api/providers")
		ctx.Request.Header.Set("Authorization", header)
		if !runOSSAPIChain(am, ctx) {
			t.Fatalf("%s: status %d, body %s", strings.Fields(header)[0], ctx.Response.StatusCode(), ctx.Response.Body())
		}
		admin, _ := ctx.UserValue(schemas.IsLocalAdminContextKey).(bool)
		assert.False(t, admin, "%s admin credentials should not run as the local admin", strings.Fields(header)[0])
	}
}

// TestSetupLockMiddleware_PublicRoutesStayOpen pins that the setup screen can bootstrap:
// health, version and is-auth-enabled answer without the setup token while locked.
func TestSetupLockMiddleware_PublicRoutesStayOpen(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, path := range []string{"/health", "/api/version", "/api/session/is-auth-enabled"} {
		am := newSetupLockedAuthMiddleware("s3cret", nil)
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(path)
		if !runOSSAPIChain(am, ctx) {
			t.Errorf("%s should stay public while locked, got %d", path, ctx.Response.StatusCode())
		}
	}
}

// TestSetupLockMiddleware_IgnoredOnceAuthEnabled pins that the setup token stops working
// the moment dashboard auth is enabled; normal session auth applies.
func TestSetupLockMiddleware_IgnoredOnceAuthEnabled(t *testing.T) {
	SetLogger(&mockLogger{})
	am := newSetupLockedAuthMiddleware("s3cret", &configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/providers")
	ctx.Request.Header.Set(SetupTokenHeader, "s3cret")
	if runOSSAPIChain(am, ctx) {
		t.Fatal("setup token must not authenticate once dashboard auth is enabled")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Errorf("status = %d, want 401", ctx.Response.StatusCode())
	}
}

// TestSetupLockMiddleware_LiftsWhenAdminEnabled pins that saving an enabled admin unlocks
// the API without a restart (UpdateAuthConfig swaps the pointer the gate reads).
func TestSetupLockMiddleware_LiftsWhenAdminEnabled(t *testing.T) {
	SetLogger(&mockLogger{})
	am := newSetupLockedAuthMiddleware("s3cret", nil)
	handler := am.SetupLockMiddleware()(func(ctx *fasthttp.RequestCtx) {})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/providers")
	handler(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Fatalf("locked status = %d, want 401", ctx.Response.StatusCode())
	}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})
	nextCalled := false
	ctx2 := &fasthttp.RequestCtx{}
	ctx2.Request.SetRequestURI("/api/providers")
	am.SetupLockMiddleware()(func(ctx *fasthttp.RequestCtx) { nextCalled = true })(ctx2)
	if !nextCalled {
		t.Error("gate should hand off to APIMiddleware once dashboard auth is enabled")
	}
}

// TestSetupLockMiddleware_SetupSessionCookie pins the dashboard path: the HttpOnly cookie
// from POST /api/session/setup stands in for the header (WebSocket upgrades included), and a
// tampered, expired, or other-token cookie is refused.
func TestSetupLockMiddleware_SetupSessionCookie(t *testing.T) {
	SetLogger(&mockLogger{})
	am := newSetupLockedAuthMiddleware("s3cret", nil)
	now := time.Now()
	valid, expires, err := am.IssueSetupSession(now)
	if err != nil {
		t.Fatal(err)
	}
	if got := expires.Sub(now); got != SetupSessionTTL {
		t.Errorf("expiry = %v, want %v", got, SetupSessionTTL)
	}
	if strings.Contains(valid, "s3cret") {
		t.Fatal("setup session cookie must not carry the setup token")
	}
	other := newSetupLockedAuthMiddleware("another-token", nil)
	otherCookie, _, err := other.IssueSetupSession(now)
	if err != nil {
		t.Fatal(err)
	}
	expired, _, err := am.IssueSetupSession(now.Add(-SetupSessionTTL - time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	tampered := valid[:len(valid)-2] + "xx"
	for _, tc := range []struct {
		name, cookie, header string
		websocket            bool
		wantNext             bool
		wantStatus           int
	}{
		{name: "valid cookie", cookie: valid, wantNext: true, wantStatus: fasthttp.StatusOK},
		{name: "valid cookie on websocket upgrade", cookie: valid, websocket: true, wantNext: true, wantStatus: fasthttp.StatusOK},
		{name: "tampered cookie", cookie: tampered, wantStatus: fasthttp.StatusUnauthorized},
		{name: "expired cookie", cookie: expired, wantStatus: fasthttp.StatusUnauthorized},
		{name: "cookie signed under another token", cookie: otherCookie, wantStatus: fasthttp.StatusUnauthorized},
		{name: "garbage cookie", cookie: "v1.notanumber.zz.zz", wantStatus: fasthttp.StatusUnauthorized},
		{name: "wrong header beats a valid cookie", cookie: valid, header: "nope", wantStatus: fasthttp.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("/api/providers")
			ctx.Request.Header.SetCookie(SetupSessionCookie, tc.cookie)
			if tc.header != "" {
				ctx.Request.Header.Set(SetupTokenHeader, tc.header)
			}
			if tc.websocket {
				ctx.Request.Header.Set("Upgrade", "websocket")
			}
			if got := runOSSAPIChain(am, ctx); got != tc.wantNext {
				t.Fatalf("next called = %v, want %v (status %d, body %s)", got, tc.wantNext, ctx.Response.StatusCode(), ctx.Response.Body())
			}
			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Errorf("status = %d, want %d", ctx.Response.StatusCode(), tc.wantStatus)
			}
			if tc.wantNext {
				if bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool); bypassed {
					t.Error("cookie-authenticated request must not be marked as an auth bypass")
				}
			}
		})
	}

	// Once dashboard auth is on, the cookie is no credential: APIMiddleware wants a session.
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/providers")
	ctx.Request.Header.SetCookie(SetupSessionCookie, valid)
	if runOSSAPIChain(am, ctx) || ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Errorf("setup session cookie must not authenticate once dashboard auth is enabled, got %d", ctx.Response.StatusCode())
	}
}

// TestSetupLockMiddleware_InferenceUnaffected pins that the gate is API-only: inference
// keeps delegating to governance (enforce_auth_on_inference) while dashboard auth is off.
func TestSetupLockMiddleware_InferenceUnaffected(t *testing.T) {
	SetLogger(&mockLogger{})
	am := newSetupLockedAuthMiddleware("s3cret", nil)
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/chat/completions")
	nextCalled := false
	am.InferenceMiddleware()(func(ctx *fasthttp.RequestCtx) { nextCalled = true })(ctx)
	if !nextCalled {
		t.Error("InferenceMiddleware must not require the setup token")
	}
}

// TestAuthMiddleware_UpdateAuthConfig_EnabledToDisabled tests disabling auth after it was enabled
func TestAuthMiddleware_UpdateAuthConfig_EnabledToDisabled(t *testing.T) {
	SetLogger(&mockLogger{})

	am := &AuthMiddleware{}
	// Start with auth enabled
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/some-endpoint")

	// First request should be blocked (auth enabled, no credentials)
	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := am.APIMiddleware()
	handler := middleware(next)
	handler(ctx)

	if nextCalled {
		t.Error("First request should be blocked when auth is enabled")
	}

	// Now disable auth
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     false,
	})

	// Second request should pass (auth disabled)
	ctx2 := &fasthttp.RequestCtx{}
	ctx2.Request.SetRequestURI("/api/some-endpoint")

	nextCalled = false
	handler(ctx2)

	if !nextCalled {
		t.Error("Second request should pass after auth is disabled")
	}
}

// TestFasthttpToHTTPRequest tests the conversion from fasthttp context to HTTPRequest
func TestFasthttpToHTTPRequest(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}

	// Set up test data
	ctx.Request.Header.SetMethod("POST")
	// Query params include: integers, floats, booleans, timestamps, and strings with special chars
	ctx.Request.SetRequestURI("/api/v1/test?limit=100&offset=50&min_cost=12.50&max_latency=1500.75&missing_cost_only=true&start_time=2023-01-15T10:30:00Z&content_search=test+query&special=%2B%26%3D%3F")
	ctx.Request.Header.Set("Content-Type", "application/json")
	ctx.Request.Header.Set("Authorization", "Bearer token123")
	ctx.Request.Header.Set("X-Request-Id", "12345")
	ctx.Request.Header.Set("X-Custom-Header", "value-with-dashes")
	ctx.Request.SetBodyString(`{"key": "value", "number": 42, "nested": {"bool": true}}`)

	// Acquire HTTPRequest from pool
	req := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(req)

	// Call the function
	fasthttpToHTTPRequest(ctx, req)

	// Verify Method
	if req.Method != "POST" {
		t.Errorf("Expected Method to be 'POST', got '%s'", req.Method)
	}

	// Verify Path (without query params)
	if req.Path != "/api/v1/test" {
		t.Errorf("Expected Path to be '/api/v1/test', got '%s'", req.Path)
	}

	// Verify Headers
	expectedHeaders := map[string]string{
		"Content-Type":    "application/json",
		"Authorization":   "Bearer token123",
		"X-Request-Id":    "12345",
		"X-Custom-Header": "value-with-dashes",
	}
	for key, expectedValue := range expectedHeaders {
		if actualValue, exists := req.Headers[key]; !exists {
			t.Errorf("Expected header '%s' to exist", key)
		} else if actualValue != expectedValue {
			t.Errorf("Expected header '%s' to be '%s', got '%s'", key, expectedValue, actualValue)
		}
	}

	// Verify Query params
	expectedQuery := map[string]string{
		"limit":             "100",                  // integer
		"offset":            "50",                   // integer
		"min_cost":          "12.50",                // float
		"max_latency":       "1500.75",              // float
		"missing_cost_only": "true",                 // boolean
		"start_time":        "2023-01-15T10:30:00Z", // timestamp
		"content_search":    "test query",           // string with space (decoded)
		"special":           "+&=?",                 // special characters (decoded)
	}
	for key, expectedValue := range expectedQuery {
		if actualValue, exists := req.Query[key]; !exists {
			t.Errorf("Expected query param '%s' to exist", key)
		} else if actualValue != expectedValue {
			t.Errorf("Expected query param '%s' to be '%s', got '%s'", key, expectedValue, actualValue)
		}
	}

	// Verify Body (JSON with various types)
	expectedBody := `{"key": "value", "number": 42, "nested": {"bool": true}}`
	if string(req.Body) != expectedBody {
		t.Errorf("Expected Body to be '%s', got '%s'", expectedBody, string(req.Body))
	}

	// Verify body is a copy, not a reference
	originalBody := ctx.Request.Body()
	if len(req.Body) > 0 && len(originalBody) > 0 {
		// Modify the HTTPRequest body
		req.Body[0] = 'X'
		// Original should remain unchanged
		if originalBody[0] == 'X' {
			t.Error("Body should be a copy, not a reference to the original")
		}
	}
}

func TestHTTPRequestHeaderRoundTripPreservesRepeatedHeaders(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Add("X-Repeated-Header", "first")
	ctx.Request.Header.Add("x-repeated-header", "second")

	req := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(req)

	fasthttpToHTTPRequest(ctx, req)

	assert.Equal(t, "first, second", req.Headers["X-Repeated-Header"])
	assert.True(t, applyHTTPRequestToCtx(ctx, req))

	var values []string
	for key, value := range ctx.Request.Header.All() {
		if strings.EqualFold(string(key), "X-Repeated-Header") {
			values = append(values, string(value))
		}
	}
	assert.Equal(t, []string{"first, second"}, values)

	roundTripReq := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(roundTripReq)
	fasthttpToHTTPRequest(ctx, roundTripReq)
	assert.Equal(t, "first, second", roundTripReq.Headers["X-Repeated-Header"])
}

func TestHTTPRequestHeaderRoundTripHandlesCombinedHeaderCaseChange(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Add("X-Repeated-Header", "first")
	ctx.Request.Header.Add("X-Repeated-Header", "second")

	req := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(req)
	fasthttpToHTTPRequest(ctx, req)

	combined := req.Headers["X-Repeated-Header"]
	delete(req.Headers, "X-Repeated-Header")
	req.Headers["x-repeated-header"] = combined

	assert.True(t, applyHTTPRequestToCtx(ctx, req))
	assert.Equal(t, [][]byte{[]byte("first, second")}, ctx.Request.Header.PeekAll("X-Repeated-Header"))
}

func TestHTTPRequestHeaderRoundTripPreservesTransferEncoding(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetContentLength(-1)

	req := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(req)
	fasthttpToHTTPRequest(ctx, req)

	assert.Equal(t, "chunked", req.Headers[fasthttp.HeaderTransferEncoding])
	assert.True(t, applyHTTPRequestToCtx(ctx, req))
	assert.Equal(t, "chunked", string(ctx.Request.Header.Peek(fasthttp.HeaderTransferEncoding)))
	assert.Equal(t, -1, ctx.Request.Header.ContentLength())

	roundTripReq := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(roundTripReq)
	fasthttpToHTTPRequest(ctx, roundTripReq)
	assert.Equal(t, "chunked", roundTripReq.Headers[fasthttp.HeaderTransferEncoding])
}

func BenchmarkFasthttpToHTTPRequestHeaders(b *testing.B) {
	for _, tc := range []struct {
		name    string
		headers [][2]string
	}{
		{
			name: "single values",
			headers: [][2]string{
				{"Content-Type", "application/json"},
				{"Anthropic-Version", "2023-06-01"},
				{"User-Agent", "bifrost-test"},
			},
		},
		{
			name: "repeated values",
			headers: [][2]string{
				{"Content-Type", "application/json"},
				{"Anthropic-Beta", "beta-one"},
				{"anthropic-beta", "beta-two"},
				{"User-Agent", "bifrost-test"},
			},
		},
		{
			name:    "10000 repeated values",
			headers: repeatedHTTPBenchmarkHeaders(10000),
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var ctx fasthttp.RequestCtx
			for _, header := range tc.headers {
				ctx.Request.Header.Add(header[0], header[1])
			}
			req := schemas.AcquireHTTPRequest()
			defer schemas.ReleaseHTTPRequest(req)
			b.ReportAllocs()
			for b.Loop() {
				clear(req.Headers)
				fasthttpToHTTPRequest(&ctx, req)
			}
		})
	}
}

func repeatedHTTPBenchmarkHeaders(count int) [][2]string {
	headers := make([][2]string, count)
	for i := range headers {
		headers[i] = [2]string{"X-Repeated-Header", "value"}
	}
	return headers
}

func BenchmarkApplyHTTPRequestHeaders(b *testing.B) {
	for _, tc := range []struct {
		name     string
		headers  [][2]string
		repeated bool
	}{
		{
			name: "single value",
			headers: [][2]string{
				{"X-Test-Header", "value"},
			},
		},
		{
			name:    "10 single values",
			headers: uniqueHTTPBenchmarkHeaders(10),
		},
		{
			name:    "50 single values",
			headers: uniqueHTTPBenchmarkHeaders(50),
		},
		{
			name:     "repeated values",
			repeated: true,
			headers: [][2]string{
				{"X-Test-Header", "first"},
				{"X-Test-Header", "second"},
			},
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodGet)
			ctx.Request.SetRequestURI("/")
			for _, header := range tc.headers {
				ctx.Request.Header.Add(header[0], header[1])
			}
			req := schemas.AcquireHTTPRequest()
			defer schemas.ReleaseHTTPRequest(req)
			fasthttpToHTTPRequest(ctx, req)

			b.ReportAllocs()
			for b.Loop() {
				if tc.repeated {
					ctx.Request.Header.Del(tc.headers[0][0])
					for _, header := range tc.headers {
						ctx.Request.Header.Add(header[0], header[1])
					}
				}
				applyHTTPRequestToCtx(ctx, req)
			}
		})
	}
}

func uniqueHTTPBenchmarkHeaders(count int) [][2]string {
	headers := make([][2]string, count)
	for i := range headers {
		headers[i] = [2]string{fmt.Sprintf("X-Test-Header-%d", i), "value"}
	}
	return headers
}

// TestCorsMiddleware_DefaultHeaders tests that default CORS headers are set
func TestCorsMiddleware_DefaultHeaders(t *testing.T) {
	SetLogger(&mockLogger{})

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"https://example.com"},
		AllowedHeaders: []string{}, // No custom headers
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Origin", "https://example.com")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check default headers are set
	expectedHeaders := "Content-Type, Authorization, X-Requested-With, X-Stainless-Timeout, X-Api-Key, X-OpenAI-Agents-SDK, X-Operation-ID, X-Bifrost-View-As, X-Bifrost-Setup-Token, MCP-Protocol-Version, Mcp-Session-Id, Mcp-Method, Mcp-Name, Last-Event-ID"
	actualHeaders := string(ctx.Response.Header.Peek("Access-Control-Allow-Headers"))
	if actualHeaders != expectedHeaders {
		t.Errorf("Expected Access-Control-Allow-Headers to be %s, got %s", expectedHeaders, actualHeaders)
	}

	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// TestCorsMiddleware_WildcardHeaders_NonCredentialed tests that wildcard allowed headers
// sets Access-Control-Allow-Headers to * for non-credentialed requests (wildcard origins).
func TestCorsMiddleware_WildcardHeaders_NonCredentialed(t *testing.T) {
	SetLogger(&mockLogger{})

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"*"},
		AllowedHeaders: []string{"*"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Origin", "https://example.com")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Non-credentialed: the wildcard is valid per spec, but never covers Authorization, so the
	// defaults stay listed beside it.
	actualHeaders := string(ctx.Response.Header.Peek("Access-Control-Allow-Headers"))
	if actualHeaders != corsAllowHeaders(nil)+", *" {
		t.Errorf("Expected Access-Control-Allow-Headers to be the defaults plus *, got %s", actualHeaders)
	}

	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// TestCorsMiddleware_WildcardHeaders_NonCredentialedPreflightAllowsAuthorization pins that a browser
// client on a wildcard-allowed origin can send a bearer token: the Fetch standard never lets "*"
// authorize the Authorization request header, so it must be listed explicitly.
func TestCorsMiddleware_WildcardHeaders_NonCredentialedPreflightAllowsAuthorization(t *testing.T) {
	SetLogger(&mockLogger{})
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"*"},
		AllowedHeaders: []string{"*"},
	}})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodOptions)
	ctx.Request.Header.Set("Origin", "https://inspector.example.com")
	ctx.Request.Header.Set("Access-Control-Request-Method", fasthttp.MethodPost)
	ctx.Request.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
	NewCorsMiddleware(config).Middleware()(func(*fasthttp.RequestCtx) {})(ctx)

	allowed := strings.Split(string(ctx.Response.Header.Peek("Access-Control-Allow-Headers")), ", ")
	if !slices.Contains(allowed, "Authorization") {
		t.Errorf("Expected Authorization to be listed explicitly, got %v", allowed)
	}
	if !slices.Contains(allowed, "*") {
		t.Errorf("Expected the wildcard to still allow other headers, got %v", allowed)
	}
	if len(ctx.Response.Header.Peek("Access-Control-Allow-Credentials")) != 0 {
		t.Error("A wildcard-matched origin must not get credentialed CORS")
	}
}

// TestCorsMiddleware_WildcardHeaders_CredentialedPreflight tests that wildcard allowed headers
// reflects Access-Control-Request-Headers for credentialed preflight requests instead of sending
// the literal *, which browsers don't treat as a wildcard when credentials are present.
func TestCorsMiddleware_WildcardHeaders_CredentialedPreflight(t *testing.T) {
	SetLogger(&mockLogger{})

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"https://example.com"},
		AllowedHeaders: []string{"*"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("OPTIONS")
	ctx.Request.Header.Set("Origin", "https://example.com")
	ctx.Request.Header.Set("Access-Control-Request-Headers", "Authorization, X-Custom-Header")

	next := func(ctx *fasthttp.RequestCtx) {
		t.Error("Next handler should not be called for preflight")
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Credentialed preflight: should reflect requested headers, not *
	actualHeaders := string(ctx.Response.Header.Peek("Access-Control-Allow-Headers"))
	if actualHeaders != "Authorization, X-Custom-Header" {
		t.Errorf("Expected Access-Control-Allow-Headers to reflect requested headers, got %s", actualHeaders)
	}

	// Should also have credentials
	creds := string(ctx.Response.Header.Peek("Access-Control-Allow-Credentials"))
	if creds != "true" {
		t.Errorf("Expected Access-Control-Allow-Credentials to be true, got %s", creds)
	}
}

// TestCorsMiddleware_WildcardHeaders_CredentialedNonPreflight tests that wildcard allowed headers
// uses defaults for credentialed non-preflight requests (no Access-Control-Request-Headers).
func TestCorsMiddleware_WildcardHeaders_CredentialedNonPreflight(t *testing.T) {
	SetLogger(&mockLogger{})

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"https://example.com"},
		AllowedHeaders: []string{"*"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Origin", "https://example.com")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Credentialed non-preflight: should use defaults (not *)
	actualHeaders := string(ctx.Response.Header.Peek("Access-Control-Allow-Headers"))
	defaultHeaders := []string{"Content-Type", "Authorization", "X-Requested-With", "X-Stainless-Timeout", "X-Api-Key"}
	for _, header := range defaultHeaders {
		if !containsHeader(actualHeaders, header) {
			t.Errorf("Expected Access-Control-Allow-Headers to contain %s, got %s", header, actualHeaders)
		}
	}
	if actualHeaders == "*" {
		t.Error("Expected Access-Control-Allow-Headers to NOT be * for credentialed requests")
	}

	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// TestCorsMiddleware_CustomHeaders tests that custom allowed headers are appended to defaults
func TestCorsMiddleware_CustomHeaders(t *testing.T) {
	SetLogger(&mockLogger{})

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"https://example.com"},
		AllowedHeaders: []string{"X-Custom-Header", "X-Another-Header"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Origin", "https://example.com")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check that custom headers are included along with defaults
	actualHeaders := string(ctx.Response.Header.Peek("Access-Control-Allow-Headers"))
	expectedHeaders := []string{
		"Content-Type",
		"Authorization",
		"X-Requested-With",
		"X-Stainless-Timeout",
		"X-Custom-Header",
		"X-Another-Header",
	}

	for _, header := range expectedHeaders {
		if !containsHeader(actualHeaders, header) {
			t.Errorf("Expected Access-Control-Allow-Headers to contain %s, got %s", header, actualHeaders)
		}
	}

	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// TestCorsMiddleware_DuplicateHeaders tests that duplicate headers are not added twice
func TestCorsMiddleware_DuplicateHeaders(t *testing.T) {
	SetLogger(&mockLogger{})

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"https://example.com"},
		// Include a header that's already in defaults
		AllowedHeaders: []string{"Content-Type", "X-Custom-Header"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Origin", "https://example.com")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check headers - Content-Type should not be duplicated
	actualHeaders := string(ctx.Response.Header.Peek("Access-Control-Allow-Headers"))

	// Count occurrences of "Content-Type"
	count := countHeaderOccurrences(actualHeaders, "Content-Type")
	if count != 1 {
		t.Errorf("Expected Content-Type to appear once, but appeared %d times in: %s", count, actualHeaders)
	}

	// Custom header should be present
	if !containsHeader(actualHeaders, "X-Custom-Header") {
		t.Errorf("Expected Access-Control-Allow-Headers to contain X-Custom-Header, got %s", actualHeaders)
	}

	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// TestCorsMiddleware_CustomHeadersWithLocalhost tests custom headers work with localhost origins
func TestCorsMiddleware_CustomHeadersWithLocalhost(t *testing.T) {
	SetLogger(&mockLogger{})

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{},
		AllowedHeaders: []string{"X-Development-Header"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Origin", "http://localhost:3000")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check that custom header is included for localhost
	actualHeaders := string(ctx.Response.Header.Peek("Access-Control-Allow-Headers"))
	if !containsHeader(actualHeaders, "X-Development-Header") {
		t.Errorf("Expected Access-Control-Allow-Headers to contain X-Development-Header for localhost, got %s", actualHeaders)
	}

	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// TestCorsMiddleware_CustomHeadersNotSetForNonAllowedOrigin tests that CORS headers (including custom) are not set for non-allowed origins
func TestCorsMiddleware_CustomHeadersNotSetForNonAllowedOrigin(t *testing.T) {
	SetLogger(&mockLogger{})

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{"https://allowed.com"},
		AllowedHeaders: []string{"X-Custom-Header"},
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Origin", "https://malicious.com")

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	middleware := NewCorsMiddleware(config).Middleware()
	handler := middleware(next)
	handler(ctx)

	// Check CORS headers are NOT set (including Allow-Headers)
	if len(ctx.Response.Header.Peek("Access-Control-Allow-Headers")) != 0 {
		t.Error("Access-Control-Allow-Headers header should not be set for non-allowed origin")
	}

	// Check next handler was still called for non-OPTIONS requests
	if !nextCalled {
		t.Error("Next handler was not called")
	}
}

// Helper function to check if a header is present in the comma-separated list
func containsHeader(headerList, header string) bool {
	headers := splitHeaders(headerList)
	for _, h := range headers {
		if h == header {
			return true
		}
	}
	return false
}

// Helper function to split and trim headers
func splitHeaders(headerList string) []string {
	// Simple split by comma and trim spaces
	var headers []string
	start := 0
	for i := 0; i < len(headerList); i++ {
		if headerList[i] == ',' {
			header := headerList[start:i]
			// Trim spaces
			for len(header) > 0 && header[0] == ' ' {
				header = header[1:]
			}
			for len(header) > 0 && header[len(header)-1] == ' ' {
				header = header[:len(header)-1]
			}
			if header != "" {
				headers = append(headers, header)
			}
			start = i + 1
		}
	}
	// Add last header
	if start < len(headerList) {
		header := headerList[start:]
		// Trim spaces
		for len(header) > 0 && header[0] == ' ' {
			header = header[1:]
		}
		for len(header) > 0 && header[len(header)-1] == ' ' {
			header = header[:len(header)-1]
		}
		if header != "" {
			headers = append(headers, header)
		}
	}
	return headers
}

// Helper function to count occurrences of a header
func countHeaderOccurrences(headerList, header string) int {
	headers := splitHeaders(headerList)
	count := 0
	for _, h := range headers {
		if h == header {
			count++
		}
	}
	return count
}

// TestFasthttpToHTTPRequest_PathParams tests that path parameters are extracted correctly
func TestFasthttpToHTTPRequest_PathParams(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}

	// Set up test data
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/v1beta/files/file-abc123")

	// Simulate what the fasthttp router does - set path params as user values
	ctx.SetUserValue("file_id", "file-abc123")
	ctx.SetUserValue("model", "gemini-pro")

	// Set some system values that should be ignored
	ctx.SetUserValue("BifrostContextKeyRequestID", "req-123")
	ctx.SetUserValue("trace_id", "trace-456")
	ctx.SetUserValue("span_id", "span-789")

	// Acquire HTTPRequest from pool
	req := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(req)

	// Call the function
	fasthttpToHTTPRequest(ctx, req)

	// Verify path parameters are extracted
	expectedPathParams := map[string]string{
		"file_id": "file-abc123",
		"model":   "gemini-pro",
	}

	if len(req.PathParams) != len(expectedPathParams) {
		t.Errorf("Expected %d path params, got %d", len(expectedPathParams), len(req.PathParams))
	}

	for key, expectedValue := range expectedPathParams {
		if actualValue, exists := req.PathParams[key]; !exists {
			t.Errorf("Expected path param '%s' to exist", key)
		} else if actualValue != expectedValue {
			t.Errorf("Expected path param '%s' to be '%s', got '%s'", key, expectedValue, actualValue)
		}
	}

	// Verify system keys are NOT in path params
	systemKeys := []string{"BifrostContextKeyRequestID", "trace_id", "span_id"}
	for _, key := range systemKeys {
		if _, exists := req.PathParams[key]; exists {
			t.Errorf("System key '%s' should not be in path params", key)
		}
	}

	// Test the helper method
	if fileID := req.CaseInsensitivePathParamLookup("file_id"); fileID != "file-abc123" {
		t.Errorf("CaseInsensitivePathParamLookup failed: expected 'file-abc123', got '%s'", fileID)
	}
	if fileID := req.CaseInsensitivePathParamLookup("FILE_ID"); fileID != "file-abc123" {
		t.Errorf("CaseInsensitivePathParamLookup should be case-insensitive: expected 'file-abc123', got '%s'", fileID)
	}
}

func TestRequestDecompressionMiddleware_SupportedEncodings(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 10,
	}})

	plainBody := []byte(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`)
	testCases := []struct {
		name     string
		encoding string
		encode   func([]byte) ([]byte, error)
	}{
		{name: "gzip", encoding: "gzip", encode: gzipCompress},
		{name: "deflate", encoding: "deflate", encode: deflateCompress},
		{name: "brotli", encoding: "br", encode: brotliCompress},
		{name: "zstd", encoding: "zstd", encode: zstdCompress},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			compressedBody, err := tc.encode(plainBody)
			if err != nil {
				t.Fatalf("failed to encode body: %v", err)
			}

			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod("POST")
			ctx.Request.Header.SetContentType("application/json")
			ctx.Request.Header.Set("Content-Encoding", tc.encoding)
			ctx.Request.SetBodyRaw(compressedBody)

			nextCalled := false
			next := func(ctx *fasthttp.RequestCtx) {
				nextCalled = true
				if string(ctx.Request.Body()) != string(plainBody) {
					t.Fatalf("expected decompressed body, got %q", string(ctx.Request.Body()))
				}
			}

			handler := RequestDecompressionMiddleware(config)(next)
			handler(ctx)

			if !nextCalled {
				t.Fatal("next handler was not called")
			}
			if got := string(ctx.Request.Header.Peek("Content-Encoding")); got != "" {
				t.Fatalf("expected content-encoding to be cleared, got %q", got)
			}
			if got := string(ctx.Request.Header.Peek("Content-Length")); got != "" {
				t.Fatalf("expected content-length to be cleared, got %q", got)
			}
		})
	}
}

func TestRequestDecompressionMiddleware_InvalidCompressedBody(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 10,
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "gzip")
	ctx.Request.SetBodyRaw([]byte("not-a-valid-gzip-payload"))

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if nextCalled {
		t.Fatal("next handler should not be called for invalid compressed payload")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", ctx.Response.StatusCode())
	}

	var bifrostErr schemas.BifrostError
	if err := json.Unmarshal(ctx.Response.Body(), &bifrostErr); err != nil {
		t.Fatalf("failed to decode error response: %v", err)
	}
	if bifrostErr.Error == nil || !strings.Contains(bifrostErr.Error.Message, "invalid compressed request body") {
		t.Fatalf("unexpected error message: %#v", bifrostErr.Error)
	}
}

func TestRequestDecompressionMiddleware_UnsupportedEncoding(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 10,
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "snappy")
	ctx.Request.SetBodyRaw([]byte("whatever"))

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if nextCalled {
		t.Fatal("next handler should not be called for unsupported content-encoding")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", ctx.Response.StatusCode())
	}

	var bifrostErr schemas.BifrostError
	if err := json.Unmarshal(ctx.Response.Body(), &bifrostErr); err != nil {
		t.Fatalf("failed to decode error response: %v", err)
	}
	// The wording is fasthttp's, wrapped by the middleware with %v, so match it
	// case-insensitively rather than pinning an upstream string. fasthttp changed
	// it from "unsupported Content-Encoding: snappy" to
	// `unsupported content-encoding: "snappy"`; what this test cares about is that
	// the unsupported encoding is reported, not how upstream capitalises it.
	if bifrostErr.Error == nil ||
		!strings.Contains(strings.ToLower(bifrostErr.Error.Message), "unsupported content-encoding") {
		t.Fatalf("unexpected error message: %#v", bifrostErr.Error)
	}
}

func TestRequestDecompressionMiddleware_DecompressedSizeLimit(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 1,
	}})

	plainBody := bytes.Repeat([]byte("a"), (1024*1024)+10)
	compressedBody, err := gzipCompress(plainBody)
	if err != nil {
		t.Fatalf("failed to gzip test payload: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "gzip")
	ctx.Request.SetBodyRaw(compressedBody)

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if nextCalled {
		t.Fatal("next handler should not be called when decompressed body exceeds limit")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusRequestEntityTooLarge {
		t.Fatalf("expected status 413, got %d", ctx.Response.StatusCode())
	}

	var bifrostErr schemas.BifrostError
	if err := json.Unmarshal(ctx.Response.Body(), &bifrostErr); err != nil {
		t.Fatalf("failed to decode error response: %v", err)
	}
	if bifrostErr.Error == nil || !strings.Contains(bifrostErr.Error.Message, "decompressed request body exceeds max allowed size") {
		t.Fatalf("unexpected error message: %#v", bifrostErr.Error)
	}
}

// TestRequestDecompressionMiddleware_ZstdOversizedWindowRejected reproduces
// an oversized-window frame end to end through the actual middleware: a
// ~9-byte zstd frame whose header declares a 512 MiB window, decoding to zero
// bytes. RequestDecompressionMiddleware runs before routing and auth, so
// without a bound on the decoder, this pre-allocates ~512 MiB per request
// regardless of MaxRequestBodySizeMB - that limit only bounds decompressed
// OUTPUT via io.LimitedReader, which never sees a byte here. The request must
// be rejected, not merely produce a small/empty body.
func TestRequestDecompressionMiddleware_ZstdOversizedWindowRejected(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 100,
	}})

	// zstd magic (28 b5 2f fd) + Frame_Header_Descriptor (00) +
	// Window_Descriptor (98 -> 512 MiB window) + empty last raw block (01 00 00).
	oversizedFrame := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x98, 0x01, 0x00, 0x00}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "zstd")
	ctx.Request.SetBodyRaw(oversizedFrame)

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if nextCalled {
		t.Fatal("next handler should not be called for an oversized-window zstd frame")
	}
	// A declared window beyond the decoder bound is a payload-too-large condition, not a
	// malformed body, so it is reported as 413 (see IsDecompressionSizeLimitError).
	if ctx.Response.StatusCode() != fasthttp.StatusRequestEntityTooLarge {
		t.Fatalf("expected status 413, got %d", ctx.Response.StatusCode())
	}
}

func TestRequestDecompressionMiddleware_EmptyBodyWithContentEncoding(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 10,
	}})

	encodings := []string{"gzip", "deflate", "br", "zstd"}
	for _, enc := range encodings {
		t.Run(enc, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod("POST")
			ctx.Request.Header.Set("Content-Encoding", enc)
			ctx.Request.SetBodyRaw([]byte{})

			nextCalled := false
			next := func(ctx *fasthttp.RequestCtx) {
				nextCalled = true
			}

			handler := RequestDecompressionMiddleware(config)(next)
			handler(ctx)

			// Empty body with Content-Encoding should return 400 (decoders fail on empty input)
			if nextCalled {
				// Some decoders may produce empty output — that's acceptable too
				return
			}
			if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
				t.Fatalf("expected status 400, got %d", ctx.Response.StatusCode())
			}
		})
	}
}

func TestRequestDecompressionMiddleware_NoContentEncoding(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 10,
	}})

	originalBody := []byte(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.SetContentType("application/json")
	ctx.Request.SetBodyRaw(originalBody)

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
		if string(ctx.Request.Body()) != string(originalBody) {
			t.Fatalf("expected body to be unchanged, got %q", string(ctx.Request.Body()))
		}
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if !nextCalled {
		t.Fatal("next handler was not called")
	}
}

func TestRequestDecompressionMiddleware_ExactSizeLimit(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 1,
	}})

	plainBody := bytes.Repeat([]byte("a"), 1024*1024) // exactly 1 MB
	compressedBody, err := gzipCompress(plainBody)
	if err != nil {
		t.Fatalf("failed to gzip test payload: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "gzip")
	ctx.Request.SetBodyRaw(compressedBody)

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
		if len(ctx.Request.Body()) != 1024*1024 {
			t.Fatalf("expected body length %d, got %d", 1024*1024, len(ctx.Request.Body()))
		}
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if !nextCalled {
		t.Fatal("next handler was not called — body exactly at limit should pass")
	}
}

// --- Streaming decompression path tests ---

// compressedCodecs are the request encodings the middleware accepts, with a test encoder each.
var compressedCodecs = []struct {
	name     string
	encoding string
	encode   func([]byte) ([]byte, error)
}{
	{name: "gzip", encoding: "gzip", encode: gzipCompress},
	{name: "deflate", encoding: "deflate", encode: deflateCompress},
	{name: "brotli", encoding: "br", encode: brotliCompress},
	{name: "zstd", encoding: "zstd", encode: zstdCompress},
}

// incompressibleBytes returns n bytes no codec shrinks, from a fixed xorshift sequence.
func incompressibleBytes(n int) []byte {
	out := make([]byte, n)
	x := uint64(0x9E3779B97F4A7C15)
	for i := range out {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		out[i] = byte(x)
	}
	return out
}

// runDecompression sends one compressed body through the middleware and reports whether the
// next handler ran.
func runDecompression(t *testing.T, config *lib.Config, encoding string, compressed []byte) (*fasthttp.RequestCtx, bool) {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", encoding)
	ctx.Request.SetBodyRaw(compressed)
	nextCalled := false
	RequestDecompressionMiddleware(config)(func(*fasthttp.RequestCtx) { nextCalled = true })(ctx)
	return ctx, nextCalled
}

// TestRequestDecompressionMiddleware_ExpansionBound pins that what a compressed body may expand
// to is bounded by what was sent, not only by the absolute cap: the middleware runs before
// routing and auth, so the cap alone lets a few hundred unauthenticated bytes become 100 MiB of
// heap. A body may grow to at most 100 times its compressed size, with a 1 MiB floor so small
// bodies are never refused, and never past the cap. Bodies within those bounds are untouched.
func TestRequestDecompressionMiddleware_ExpansionBound(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{MaxRequestBodySizeMB: 100}})

	// A compressed length whose expansion would overflow int is still allowed the cap, not wrapped
	// to a negative product and clamped to the floor. On a 32-bit build that is a 22 MiB body.
	const capBytes = 100 << 20
	if got := decompressionAllowance(math.MaxInt/requestDecompressionMaxRatio+1, capBytes); got != capBytes {
		t.Fatalf("a length whose expansion overflows int must be allowed the cap %d, got %d", capBytes, got)
	}
	if got := decompressionAllowance(math.MaxInt, capBytes); got != capBytes {
		t.Fatalf("the largest length must be allowed the cap %d, got %d", capBytes, got)
	}

	bomb := make([]byte, 2<<20) // 2 MiB of zeros: a few hundred bytes on the wire
	for _, codec := range compressedCodecs {
		t.Run(codec.name+" bomb", func(t *testing.T) {
			compressed, err := codec.encode(bomb)
			if err != nil {
				t.Fatal(err)
			}
			if len(compressed) > 8<<10 {
				t.Fatalf("test bomb is %d bytes compressed, expected a few hundred", len(compressed))
			}
			ctx, nextCalled := runDecompression(t, config, codec.encoding, compressed)
			if nextCalled {
				t.Fatalf("a %d-byte body expanding to %d bytes must be refused before the router", len(compressed), len(bomb))
			}
			if ctx.Response.StatusCode() != fasthttp.StatusRequestEntityTooLarge {
				t.Fatalf("expected 413, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
			}
			if !strings.Contains(string(ctx.Response.Body()), "expansion") {
				t.Fatalf("the refusal must name the expansion bound, got %s", ctx.Response.Body())
			}
		})
	}

	// Under the floor, compressibility does not matter.
	small := make([]byte, 512<<10)
	compressed, err := gzipCompress(small)
	if err != nil {
		t.Fatal(err)
	}
	if ctx, nextCalled := runDecompression(t, config, "gzip", compressed); !nextCalled {
		t.Fatalf("a body under the floor must pass however well it compresses: %d %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	// Above the floor, a body within the ratio passes.
	within := incompressibleBytes(2 << 20)
	compressed, err = gzipCompress(within)
	if err != nil {
		t.Fatal(err)
	}
	if ctx, nextCalled := runDecompression(t, config, "gzip", compressed); !nextCalled {
		t.Fatalf("a body within the ratio must pass: %d %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

// TestRequestDecompressionMiddleware_InFlightBudget pins that buffered decompressions cannot
// stack up without bound: the bytes each one inflates are charged to a budget of four times the
// cap for the life of the request, and a request that cannot be charged is answered 503 rather
// than given another buffer.
func TestRequestDecompressionMiddleware_InFlightBudget(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{MaxRequestBodySizeMB: 1}})
	compressed, err := gzipCompress(make([]byte, 1024*1024))
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	handler := RequestDecompressionMiddleware(config)(func(*fasthttp.RequestCtx) {
		entered <- struct{}{}
		<-release
	})
	send := func() *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod("POST")
		ctx.Request.Header.Set("Content-Encoding", "gzip")
		ctx.Request.SetBodyRaw(compressed)
		handler(ctx)
		return ctx
	}

	// Each body inflates to the whole 1 MiB cap, so four fill the 4 MiB budget.
	done := make(chan struct{})
	for range 4 {
		go func() {
			send()
			done <- struct{}{}
		}()
	}
	for range 4 {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the first four requests must be admitted")
		}
	}
	fifth := make(chan *fasthttp.RequestCtx, 1)
	go func() { fifth <- send() }()
	select {
	case ctx := <-fifth:
		if ctx.Response.StatusCode() != fasthttp.StatusServiceUnavailable {
			t.Fatalf("the fifth request must be refused with 503 while the budget is held, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
		}
	case <-entered:
		close(release)
		t.Fatal("the fifth request was admitted while four held the whole budget")
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the fifth request neither returned nor entered the handler")
	}
	close(release)
	for range 4 {
		<-done
	}
	// The reservations end with their requests.
	release = make(chan struct{})
	close(release)
	if ctx := send(); ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("a request after the others returned must be admitted, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

// sdkLikeJSONBody builds a chat request of about inflatedLen bytes whose content mixes prose with
// base64 noise, so it gzips at a ratio typical of real SDK payloads (single digits) rather than
// the hundreds that runs of one byte reach.
func sdkLikeJSONBody(t testing.TB, inflatedLen int) []byte {
	t.Helper()
	noise := make([]byte, 150)
	prose := strings.Repeat("The quarterly report shows revenue growth across every region. ", 13)
	var content strings.Builder
	for content.Len() < inflatedLen {
		if _, err := cryptoRand.Read(noise); err != nil {
			t.Fatal(err)
		}
		content.WriteString(base64.StdEncoding.EncodeToString(noise))
		content.WriteString(prose)
	}
	return []byte(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"` + content.String() + `"}]}`)
}

// TestRequestDecompressionMiddleware_ConcurrentMultiMBGzipNotRefused pins that ordinary gzipped
// SDK bodies are not refused just because several are in flight at once. Each body is past
// cap/100 compressed, so its expansion allowance is the whole cap; the in-flight budget must be
// charged for what the bodies really inflate to, not for that allowance, or the fifth concurrent
// request is answered 503 while the process holds a fraction of the budget.
func TestRequestDecompressionMiddleware_ConcurrentMultiMBGzipNotRefused(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{MaxRequestBodySizeMB: 10}})
	plain := sdkLikeJSONBody(t, 2*1024*1024)
	compressed, err := gzipCompress(plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(compressed) <= requestBodyCap(config)/requestDecompressionMaxRatio {
		t.Fatalf("fixture must be past cap/%d compressed to exercise a full-cap allowance, got %d bytes", requestDecompressionMaxRatio, len(compressed))
	}

	const concurrent = 8
	entered := make(chan struct{}, concurrent)
	release := make(chan struct{})
	handler := RequestDecompressionMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		if !bytes.Equal(ctx.Request.Body(), plain) {
			t.Errorf("decompressed body differs from what was sent: got %d bytes, want %d", len(ctx.Request.Body()), len(plain))
		}
		entered <- struct{}{}
		<-release
	})
	results := make(chan *fasthttp.RequestCtx, concurrent)
	for range concurrent {
		go func() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod("POST")
			ctx.Request.Header.Set("Content-Encoding", "gzip")
			ctx.Request.SetBodyRaw(compressed)
			handler(ctx)
			results <- ctx
		}()
	}
	for i := range concurrent {
		select {
		case <-entered:
		case ctx := <-results:
			close(release)
			t.Fatalf("after %d of %d concurrent %d-byte gzip bodies (%d bytes inflated each, %d MiB cap) were admitted, one was refused with %d: %s",
				i, concurrent, len(compressed), len(plain), config.ClientSettings().MaxRequestBodySizeMB, ctx.Response.StatusCode(), ctx.Response.Body())
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatalf("only %d of %d concurrent requests reached the handler", i, concurrent)
		}
	}
	close(release)
	for range concurrent {
		if ctx := <-results; ctx.Response.StatusCode() != fasthttp.StatusOK {
			t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
		}
	}
}

// TestRequestDecompressionMiddleware_BudgetReleasedOnFailedDecode pins that a decompression that
// fails part way, past the expansion bound or on a corrupt stream, gives back whatever budget it
// had charged: afterwards requests that need the whole budget at once are all admitted.
func TestRequestDecompressionMiddleware_BudgetReleasedOnFailedDecode(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{MaxRequestBodySizeMB: 1}})
	full, err := gzipCompress(make([]byte, 1024*1024))
	if err != nil {
		t.Fatal(err)
	}
	bomb, err := gzipCompress(make([]byte, 2*1024*1024))
	if err != nil {
		t.Fatal(err)
	}
	truncated := full[:len(full)/2]

	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	hold := false
	handler := RequestDecompressionMiddleware(config)(func(*fasthttp.RequestCtx) {
		if hold {
			entered <- struct{}{}
			<-release
		}
	})
	send := func(body []byte) *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod("POST")
		ctx.Request.Header.Set("Content-Encoding", "gzip")
		ctx.Request.SetBodyRaw(body)
		handler(ctx)
		return ctx
	}
	for range 4 {
		if ctx := send(bomb); ctx.Response.StatusCode() != fasthttp.StatusRequestEntityTooLarge {
			t.Fatalf("bomb: expected 413, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
		}
		if ctx := send(truncated); ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
			t.Fatalf("truncated gzip: expected 400, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
		}
	}

	// Four 1 MiB bodies need the whole 4 MiB budget; any leak above would refuse one of them.
	hold = true
	results := make(chan *fasthttp.RequestCtx, 4)
	for range 4 {
		go func() { results <- send(full) }()
	}
	for range 4 {
		select {
		case <-entered:
		case ctx := <-results:
			close(release)
			t.Fatalf("budget leaked by failed decodes: a 1 MiB body was refused with %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("the four full-size requests did not reach the handler")
		}
	}
	close(release)
	for range 4 {
		<-results
	}
}

func TestShouldStreamDecompress(t *testing.T) {
	defaultThreshold := int(schemas.DefaultLargePayloadRequestThresholdBytes)
	tests := []struct {
		name            string
		contentLength   int
		customThreshold int64 // 0 means no custom threshold (use default)
		want            bool
	}{
		{"chunked (CL=-1)", -1, 0, true},
		{"empty body (CL=0)", 0, 0, false},
		{"small body", 100, 0, false},
		{"at default threshold", defaultThreshold, 0, false},
		{"above default threshold", defaultThreshold + 1, 0, true},
		// Custom enterprise threshold (1MB) — body at 2MB should stream.
		{"above custom threshold", 2 * 1024 * 1024, 1 * 1024 * 1024, true},
		// Custom enterprise threshold (20MB) — body at default 10MB+1 should NOT stream.
		{"below custom threshold", defaultThreshold + 1, 20 * 1024 * 1024, false},
		// Chunked always streams regardless of custom threshold.
		{"chunked with custom threshold", -1, 50 * 1024 * 1024, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &lib.Config{}
			if tt.customThreshold > 0 {
				cfg.StreamingDecompressThreshold = func() int64 { return tt.customThreshold }
			}
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.Set("Content-Encoding", "gzip")
			if tt.contentLength >= 0 {
				ctx.Request.Header.SetContentLength(tt.contentLength)
			} else {
				// Simulate chunked: set body stream with unknown size
				ctx.Request.SetBodyStream(bytes.NewReader(nil), -1)
			}
			if got := shouldStreamDecompress(cfg, ctx); got != tt.want {
				t.Errorf("shouldStreamDecompress() = %v, want %v (CL=%d, threshold=%d)", got, tt.want, tt.contentLength, tt.customThreshold)
			}
		})
	}
}

// TestShouldStreamDecompressFollowsAThresholdThatChanges checks that the streaming threshold is
// asked for on every request, so a size changed while the server runs applies to the next request.
func TestShouldStreamDecompressFollowsAThresholdThatChanges(t *testing.T) {
	var threshold atomic.Int64
	threshold.Store(4096)
	cfg := &lib.Config{StreamingDecompressThreshold: threshold.Load}
	request := func() *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.Set("Content-Encoding", "gzip")
		ctx.Request.Header.SetContentLength(2048)
		return ctx
	}
	if shouldStreamDecompress(cfg, request()) {
		t.Fatal("a 2048-byte body streamed under a 4096-byte threshold")
	}
	threshold.Store(1024)
	if !shouldStreamDecompress(cfg, request()) {
		t.Fatal("a 2048-byte body did not stream once the threshold dropped to 1024 bytes")
	}
}

func TestRequestDecompressionMiddleware_StreamingPath_ChunkedGzip(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 100,
	}})

	plainBody := []byte(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`)
	compressedBody, err := gzipCompress(plainBody)
	if err != nil {
		t.Fatalf("failed to gzip: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "gzip")
	// Chunked: SetBodyStream with size -1 triggers the streaming path
	ctx.Request.SetBodyStream(bytes.NewReader(compressedBody), -1)

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
		// Content-Encoding should be cleared
		if ce := string(ctx.Request.Header.Peek("Content-Encoding")); ce != "" {
			t.Errorf("expected Content-Encoding to be cleared, got %q", ce)
		}
		// Body should be correctly decompressed
		body := ctx.Request.Body()
		if string(body) != string(plainBody) {
			t.Errorf("decompressed body mismatch: got %d bytes, want %d bytes", len(body), len(plainBody))
		}
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if !nextCalled {
		t.Fatal("next handler was not called")
	}
}

// trickleThenFail returns data, then err, as a client that declared a long body and stopped.
type trickleThenFail struct {
	data []byte
	err  error
}

func (r *trickleThenFail) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// TestReadCompressedBodyAllocatesAsBytesArrive asserts a compressed body of known length is held
// in pooled chunks: a client that declares a near-cap Content-Length and sends little pins at most
// one chunk, not a buffer of the declared size. Bodies read back exactly, including when chunks are
// reused across bodies and when the last chunk is only partly filled; a drained reader stays at
// EOF; a short body fails as an unexpected EOF; an over-cap length is refused before any read.
func TestReadCompressedBodyAllocatesAsBytesArrive(t *testing.T) {
	const declared = 64 << 20
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := readCompressedBody(&trickleThenFail{data: bytes.Repeat([]byte("z"), 1024), err: io.ErrUnexpectedEOF}, declared, 128<<20)
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("a body that stops short must fail")
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > compressedBodyChunkSize+64<<10 {
		t.Errorf("a %d-byte declared body that sent 1 KB allocated %d bytes; it must pin at most one %d-byte chunk", declared, allocated, compressedBodyChunkSize)
	}

	// Two bodies of different content and size, the second reusing the first's chunks: the
	// second's last chunk is partly filled over bytes the first wrote.
	first := bytes.Repeat([]byte("A"), 3*compressedBodyChunkSize)
	second := append(bytes.Repeat([]byte("b"), compressedBodyChunkSize), bytes.Repeat([]byte("c"), 1000)...)
	for _, body := range [][]byte{first, second, first} {
		r, err := readCompressedBody(bytes.NewReader(body), len(body), 128<<20)
		if err != nil {
			t.Fatalf("read %d-byte body: %v", len(body), err)
		}
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("%d-byte body: err %v, %d bytes back, equal %v", len(body), err, len(got), bytes.Equal(got, body))
		}
		if n, err := r.Read(make([]byte, 16)); n != 0 || err != io.EOF {
			t.Errorf("read after the end: %d, %v; want 0, EOF", n, err)
		}
	}
	r, err := readCompressedBody(bytes.NewReader(second), len(second), 128<<20)
	if err != nil {
		t.Fatal(err)
	}
	var drained bytes.Buffer
	if n, err := io.Copy(&drained, r); err != nil || n != int64(len(second)) || !bytes.Equal(drained.Bytes(), second) {
		t.Errorf("WriteTo drain: %d bytes, err %v, equal %v", n, err, bytes.Equal(drained.Bytes(), second))
	}

	if _, err := readCompressedBody(bytes.NewReader(first[:compressedBodyChunkSize+100]), len(first), 128<<20); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("short body: err %v, want io.ErrUnexpectedEOF", err)
	}
	if _, err := readCompressedBody(bytes.NewReader(first), 129<<20, 128<<20); !errors.Is(err, errCompressedBodyTooLarge) {
		t.Errorf("over-cap length: err %v, want errCompressedBodyTooLarge", err)
	}
	if r, err := readCompressedBody(bytes.NewReader(nil), 0, 128<<20); err != nil {
		t.Errorf("empty body: %v", err)
	} else if got, _ := io.ReadAll(r); len(got) != 0 {
		t.Errorf("empty body: %q", got)
	}
}

// BenchmarkReadCompressedBody measures reading a compressed body of known length as the
// streaming decompression path does (bodies over the large-payload threshold, 10 MB by default):
// complete bodies are read and drained like the decompressor reads them, and stalled bodies
// declare a large Content-Length, send 1 KB and stop, which is the memory a client that never
// finishes its upload pins until the read timeout.
func BenchmarkReadCompressedBody(b *testing.B) {
	for _, size := range []int{1 << 20, 10 << 20, 16 << 20, 64 << 20, 128 << 20} {
		body := bytes.Repeat([]byte("z"), size)
		b.Run(fmt.Sprintf("complete/%dMB", size>>20), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				r, err := readCompressedBody(bytes.NewReader(body), size, 256<<20)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := io.Copy(io.Discard, r); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	sent := bytes.Repeat([]byte("z"), 1024)
	for _, declared := range []int{16 << 20, 64 << 20, 128 << 20} {
		b.Run(fmt.Sprintf("stalled/%dMB-declared-1KB-sent", declared>>20), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := readCompressedBody(&trickleThenFail{data: sent, err: io.ErrUnexpectedEOF}, declared, 256<<20); err == nil {
					b.Fatal("a stalled body must fail")
				}
			}
		})
	}
}

// serveStreamingRequest sends req to handler through a real fasthttp server with
// StreamRequestBody on (as enterprise runs with large payloads enabled, and the gateway runs by
// default), so the handler sees fasthttp's own connection-backed body stream. Cleanup closes the
// client's kept-alive connection, shuts the server down and waits for Serve to return before the
// listener is closed, so nothing the test started outlives it.
func serveStreamingRequest(tb testing.TB, handler fasthttp.RequestHandler, maxBodyBytes int, req *fasthttp.Request) *fasthttp.Response {
	tb.Helper()
	ln := fasthttputil.NewInmemoryListener()
	srv := &fasthttp.Server{Handler: handler, StreamRequestBody: true, DisablePreParseMultipartForm: true, MaxRequestBodySize: maxBodyBytes}
	served := make(chan struct{})
	go func() {
		defer close(served)
		srv.Serve(ln) //nolint:errcheck
	}()
	client := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return ln.Dial() }}
	tb.Cleanup(func() {
		client.CloseIdleConnections()
		srv.Shutdown() //nolint:errcheck
		<-served
		ln.Close()
	})
	resp := &fasthttp.Response{}
	if err := client.Do(req, resp); err != nil {
		tb.Fatalf("request failed: %v", err)
	}
	return resp
}

// TestServeStreamingRequestTearsDownServer asserts serveStreamingRequest's cleanup stops the server
// it started: no goroutine is left in Server.Serve or serving the kept-alive connection
// (Server.serveConn) when the test ends, instead of waiting for the client's idle timeout to close
// the connection. fasthttp's own background loops (worker and connection cleaners, the server date
// ticker) exit on their own timers and are not counted.
func TestServeStreamingRequestTearsDownServer(t *testing.T) {
	serverGoroutines := func() int {
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		return strings.Count(stacks, "fasthttp.(*Server).serveConn(") + strings.Count(stacks, "fasthttp.(*Server).Serve(")
	}
	before := serverGoroutines()
	t.Run("serve", func(t *testing.T) {
		req := &fasthttp.Request{}
		req.SetRequestURI("http://bifrost/v1/chat/completions")
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetBodyString(`{"model":"openai/gpt-4o-mini"}`)
		resp := serveStreamingRequest(t, func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(fasthttp.StatusOK) }, 1<<20, req)
		if resp.StatusCode() != fasthttp.StatusOK {
			t.Fatalf("status %d, want 200", resp.StatusCode())
		}
	})
	deadline := time.Now().Add(2 * time.Second)
	for serverGoroutines() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := serverGoroutines(); n > before {
		t.Errorf("%d goroutines still in Server.Serve or Server.serveConn after cleanup, %d before: the test server was not shut down", n, before)
	}
}

// TestRequestDecompressionMiddleware_StreamingPath_RealRequestStream pins the streaming
// decompression path against fasthttp's real request stream. The middleware wrapped that stream
// and then called SetBodyStream, which releases it, so the first read of the decompressed body
// panicked with "BUG: reading released body stream" for any compressed body over the 10 MB
// streaming threshold. The other streaming-path tests set a bytes.Reader as the stream, which
// fasthttp does not release, so they never saw it.
func TestRequestDecompressionMiddleware_StreamingPath_RealRequestStream(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{MaxRequestBodySizeMB: 100}})
	raw := make([]byte, 9<<20)
	if _, err := cryptoRand.Read(raw); err != nil {
		t.Fatal(err)
	}
	plain := []byte(base64.StdEncoding.EncodeToString(raw)) // ~12 MB; compresses to ~9 MB
	compressed, err := gzipCompress(append(plain, plain[:4<<20]...))
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(compressed)) <= schemas.DefaultLargePayloadRequestThresholdBytes {
		t.Fatalf("compressed body %d bytes must exceed the %d-byte streaming threshold", len(compressed), schemas.DefaultLargePayloadRequestThresholdBytes)
	}
	wantLen := len(plain) + 4<<20

	var gotLen int
	var readPanic any
	handler := RequestDecompressionMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		defer func() { readPanic = recover() }()
		gotLen = len(ctx.Request.Body())
		ctx.SetStatusCode(fasthttp.StatusOK)
	})
	req := &fasthttp.Request{}
	req.SetRequestURI("http://bifrost/v1/chat/completions")
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.Set("Content-Encoding", "gzip")
	req.SetBody(compressed)
	resp := serveStreamingRequest(t, handler, 100<<20, req)

	if readPanic != nil {
		t.Fatalf("reading the decompressed body panicked: %v", readPanic)
	}
	if resp.StatusCode() != fasthttp.StatusOK || gotLen != wantLen {
		t.Errorf("status=%d decompressed=%d bytes, want 200 and %d bytes; body: %.200s", resp.StatusCode(), gotLen, wantLen, resp.Body())
	}
}

// TestRequestDecompressionMiddleware_StreamingPath_CompressedOverLimit asserts a compressed body
// over the request limit is refused with 413 before it is read, now that the streaming path reads
// the compressed bytes into memory.
func TestRequestDecompressionMiddleware_StreamingPath_CompressedOverLimit(t *testing.T) {
	const limitMB = 1
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{MaxRequestBodySizeMB: limitMB}})
	config.StreamingDecompressThreshold = func() int64 { return 1024 }
	raw := make([]byte, 2<<20)
	if _, err := cryptoRand.Read(raw); err != nil {
		t.Fatal(err)
	}
	compressed, err := gzipCompress(raw) // random: stays ~2 MB compressed
	if err != nil {
		t.Fatal(err)
	}
	called := false
	handler := RequestDecompressionMiddleware(config)(func(*fasthttp.RequestCtx) { called = true })

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.Header.Set("Content-Encoding", "gzip")
	ctx.Request.SetBodyStream(bytes.NewReader(compressed), -1)
	handler(ctx)

	if called {
		t.Error("handler ran for a compressed body over the request limit")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413; body: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

// TestRequestDecompressionMiddleware_StreamingPath_OverLimitClosesConnection asserts that refusing
// a compressed body over the request limit on a streaming server closes the connection. The body
// is refused from its Content-Length without being read, so on a kept-alive connection its bytes
// would be parsed as the next request.
func TestRequestDecompressionMiddleware_StreamingPath_OverLimitClosesConnection(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{MaxRequestBodySizeMB: 1}})
	config.StreamingDecompressThreshold = func() int64 { return 1024 }
	raw := make([]byte, 2<<20)
	if _, err := cryptoRand.Read(raw); err != nil {
		t.Fatal(err)
	}
	compressed, err := gzipCompress(raw) // random: stays ~2 MB compressed, over the 1 MB limit
	if err != nil {
		t.Fatal(err)
	}
	handlerRan := false
	handler := RequestDecompressionMiddleware(config)(func(*fasthttp.RequestCtx) { handlerRan = true })
	req := &fasthttp.Request{}
	req.SetRequestURI("http://bifrost/v1/chat/completions")
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.Set("Content-Encoding", "gzip")
	req.SetBody(compressed)
	resp := serveStreamingRequest(t, handler, 100<<20, req)

	if resp.StatusCode() != fasthttp.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413: %s", resp.StatusCode(), resp.Body())
	}
	if handlerRan {
		t.Error("handler ran for a compressed body over the limit")
	}
	if !resp.ConnectionClose() {
		t.Error("413 for an unread compressed body must close the connection")
	}
}

func TestRequestDecompressionMiddleware_StreamingPath_AllEncodings(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 100,
	}})

	plainBody := []byte(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`)
	testCases := []struct {
		name     string
		encoding string
		encode   func([]byte) ([]byte, error)
	}{
		{name: "gzip", encoding: "gzip", encode: gzipCompress},
		{name: "deflate", encoding: "deflate", encode: deflateCompress},
		{name: "brotli", encoding: "br", encode: brotliCompress},
		{name: "zstd", encoding: "zstd", encode: zstdCompress},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			compressedBody, err := tc.encode(plainBody)
			if err != nil {
				t.Fatalf("failed to encode body: %v", err)
			}

			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod("POST")
			ctx.Request.Header.Set("Content-Encoding", tc.encoding)
			// Use chunked (-1) to trigger streaming path regardless of compressed size
			ctx.Request.SetBodyStream(bytes.NewReader(compressedBody), -1)

			nextCalled := false
			next := func(ctx *fasthttp.RequestCtx) {
				nextCalled = true
				body := ctx.Request.Body()
				if string(body) != string(plainBody) {
					t.Fatalf("expected decompressed body, got %q", string(body))
				}
			}

			handler := RequestDecompressionMiddleware(config)(next)
			handler(ctx)

			if !nextCalled {
				t.Fatal("next handler was not called")
			}
			if got := string(ctx.Request.Header.Peek("Content-Encoding")); got != "" {
				t.Fatalf("expected content-encoding to be cleared, got %q", got)
			}
		})
	}
}

// TestRequestDecompressionMiddleware_StreamingPath_ReleasedOnPanic asserts the pooled
// streaming decompressor is released even when the handler chain panics and
// RecoveryMiddleware recovers it. zstd is used because ReleaseZstdDecoder calls
// Reset(nil), which detaches the source: a released decoder can no longer yield
// the body, while an unreleased one still can.
func TestRequestDecompressionMiddleware_StreamingPath_ReleasedOnPanic(t *testing.T) {
	SetLogger(&mockLogger{})
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 100,
	}})

	plainBody := []byte(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`)
	compressedBody, err := zstdCompress(plainBody)
	if err != nil {
		t.Fatalf("failed to encode body: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "zstd")
	// Chunked (-1) triggers the streaming path regardless of compressed size.
	ctx.Request.SetBodyStream(bytes.NewReader(compressedBody), -1)

	var decoder io.Reader
	panicking := func(ctx *fasthttp.RequestCtx) {
		decoder = ctx.RequestBodyStream()
		panic("boom")
	}
	RecoveryMiddleware(newRecoveryTestCors(t))(RequestDecompressionMiddleware(config)(panicking))(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", ctx.Response.StatusCode(), fasthttp.StatusInternalServerError)
	}
	if decoder == nil {
		t.Fatal("handler did not observe the streaming decompressor")
	}
	if got, _ := io.ReadAll(decoder); bytes.Equal(got, plainBody) {
		t.Error("streaming decompressor was not released after a recovered panic")
	}
}

func TestRequestDecompressionMiddleware_StreamingPath_InvalidBody(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 100,
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "gzip")
	// Chunked with invalid gzip data → streaming path → error
	ctx.Request.SetBodyStream(bytes.NewReader([]byte("not-a-valid-gzip-payload")), -1)

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if nextCalled {
		t.Fatal("next handler should not be called for invalid compressed payload")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", ctx.Response.StatusCode())
	}
}

func TestRequestDecompressionMiddleware_StreamingPath_UnsupportedEncoding(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 100,
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "snappy")
	ctx.Request.SetBodyStream(bytes.NewReader([]byte("whatever")), -1)

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if nextCalled {
		t.Fatal("next handler should not be called for unsupported encoding")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", ctx.Response.StatusCode())
	}
}

func TestRequestDecompressionMiddleware_BufferedPath_SmallGzip(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 10,
	}})

	plainBody := []byte(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`)
	compressedBody, err := gzipCompress(plainBody)
	if err != nil {
		t.Fatalf("failed to gzip: %v", err)
	}

	// Verify compressed body is below threshold (should use buffered path)
	if int64(len(compressedBody)) > schemas.DefaultLargePayloadRequestThresholdBytes {
		t.Skip("compressed body unexpectedly exceeds threshold")
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "gzip")
	// SetBodyRaw with known small Content-Length → buffered path
	ctx.Request.SetBodyRaw(compressedBody)

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
		if string(ctx.Request.Body()) != string(plainBody) {
			t.Fatalf("expected decompressed body, got %q", string(ctx.Request.Body()))
		}
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if !nextCalled {
		t.Fatal("next handler was not called")
	}
}

func TestRequestDecompressionMiddleware_StreamingPath_LargeGzip(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 100,
	}})

	// Random bytes are incompressible — compressed size ≈ input size + gzip overhead.
	bodySize := int(schemas.DefaultLargePayloadRequestThresholdBytes) + 1024*1024
	plainBody := make([]byte, bodySize)
	if _, err := cryptoRand.Read(plainBody); err != nil {
		t.Fatalf("failed to generate random data: %v", err)
	}
	compressedBody, err := gzipCompress(plainBody)
	if err != nil {
		t.Fatalf("failed to gzip: %v", err)
	}

	if int64(len(compressedBody)) <= schemas.DefaultLargePayloadRequestThresholdBytes {
		t.Skipf("compressed body %d bytes is below threshold %d",
			len(compressedBody), schemas.DefaultLargePayloadRequestThresholdBytes)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "gzip")
	ctx.Request.Header.SetContentLength(len(compressedBody))
	ctx.Request.SetBodyStream(bytes.NewReader(compressedBody), len(compressedBody))

	nextCalled := false
	next := func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
		if ce := string(ctx.Request.Header.Peek("Content-Encoding")); ce != "" {
			t.Errorf("expected Content-Encoding to be cleared, got %q", ce)
		}
		body := ctx.Request.Body()
		if len(body) != len(plainBody) {
			t.Errorf("decompressed body length: got %d, want %d", len(body), len(plainBody))
		}
		if !bytes.Equal(body, plainBody) {
			t.Error("decompressed body content does not match original")
		}
	}

	handler := RequestDecompressionMiddleware(config)(next)
	handler(ctx)

	if !nextCalled {
		t.Fatal("next handler was not called")
	}
}

func gzipCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(data); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// deflateCompress produces zlib-wrapped DEFLATE (RFC 1950) — the correct
// format for HTTP Content-Encoding "deflate" per RFC 9110 §8.4.1.2.
func deflateCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := zlib.NewWriterLevel(&buf, zlib.DefaultCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func brotliCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := brotli.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func zstdCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(enc, bytes.NewReader(data)); err != nil {
		enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// captureTracePlugin is an ObservabilityPlugin that captures the root span status and
// the root and llm.call span timestamps from a flushed trace. Values are copied
// synchronously inside Inject because the tracer releases the pooled trace once
// Inject returns.
type captureTracePlugin struct {
	done           chan struct{}
	rootStart      time.Time
	rootEnd        time.Time
	rootStatus     schemas.SpanStatus
	rootStatusCode any
	llmEnd         time.Time
	foundLLM       bool
}

func (p *captureTracePlugin) GetName() string { return "capture-trace" }
func (p *captureTracePlugin) Cleanup() error  { return nil }
func (p *captureTracePlugin) Inject(_ context.Context, trace *schemas.Trace) error {
	defer close(p.done)
	if trace == nil || trace.RootSpan == nil {
		return nil
	}
	p.rootStart = trace.RootSpan.StartTime
	p.rootEnd = trace.RootSpan.EndTime
	p.rootStatus = trace.RootSpan.Status
	p.rootStatusCode = trace.RootSpan.Attributes["http.status_code"]
	for _, span := range trace.Spans {
		if span != nil && span.Kind == schemas.SpanKindLLMCall {
			p.llmEnd = span.EndTime
			p.foundLLM = true
		}
	}
	return nil
}

// TestTracingMiddleware_StreamingRootSpanEndsAfterLLMSpan asserts that for a deferred
// (streaming) request the root HTTP span is ended by the trace completer — after the
// stream drains — rather than at handler return. Before the fix the middleware ended
// the root span in its defer, so the root closed before the deferred llm.call span,
// making the child appear longer than its parent in trace viewers.
func TestTracingMiddleware_StreamingRootSpanEndsAfterLLMSpan(t *testing.T) {
	store := tracing.NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := tracing.NewTracer(store, nil, nil)
	defer tracer.Stop()

	plugin := &captureTracePlugin{done: make(chan struct{})}
	tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)

	tm := NewTracingMiddleware(tracer)

	var traceID, rootSpanID string
	var completer func([]schemas.PluginLogEntry)
	next := func(ctx *fasthttp.RequestCtx) {
		traceID, _ = ctx.UserValue(schemas.BifrostContextKeyTraceID).(string)
		rootSpanID, _ = ctx.UserValue(schemas.BifrostContextKeySpanID).(string)
		completer, _ = ctx.UserValue(schemas.BifrostContextKeyTraceCompleter).(func([]schemas.PluginLogEntry))
		// Mark this as a deferred (streaming) request so the middleware leaves the
		// root span open for the completer to end.
		ctx.SetUserValue(schemas.BifrostContextKeyDeferTraceCompletion, true)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/openai/v1/chat/completions")
	ctx.Request.Header.SetMethod("POST")
	// Runs setup, next, and the middleware defer (which must NOT end the root span
	// because the request is deferred).
	tm.Middleware()(next)(ctx)

	if traceID == "" {
		t.Fatal("middleware did not set a trace ID")
	}
	if completer == nil {
		t.Fatal("middleware did not set a trace completer")
	}

	// Simulate the provider goroutine: the deferred llm.call span ends mid-stream...
	goCtx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	goCtx = context.WithValue(goCtx, schemas.BifrostContextKeySpanID, rootSpanID)
	_, llmHandle := tracer.StartSpan(goCtx, "chat test-model", schemas.SpanKindLLMCall)
	time.Sleep(10 * time.Millisecond)
	tracer.EndSpan(llmHandle, schemas.SpanStatusOk, "")

	// ...and the trace completer fires after the stream fully drains.
	completer(nil)

	select {
	case <-plugin.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trace injection")
	}

	if !plugin.foundLLM {
		t.Fatal("llm.call span not found in flushed trace")
	}
	if plugin.rootEnd.IsZero() {
		t.Fatal("root span EndTime is zero — it was never ended")
	}
	if plugin.rootEnd.Before(plugin.llmEnd) {
		t.Fatalf("root span ended before llm.call span: root.EndTime=%v, llm.EndTime=%v", plugin.rootEnd, plugin.llmEnd)
	}
	if !plugin.rootEnd.After(plugin.rootStart) {
		t.Fatalf("root span has non-positive duration: start=%v, end=%v", plugin.rootStart, plugin.rootEnd)
	}
}

// TestTracingMiddleware_StoresDimAttributesOnTrace verifies that the
// TracingMiddleware lands x-bf-dim-* headers on TraceAttrDimensions so
// observability plugins can propagate them onto child spans when enabled.
func TestTracingMiddleware_StoresDimAttributesOnTrace(t *testing.T) {
	store := tracing.NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := tracing.NewTracer(store, nil, nil)
	defer tracer.Stop()

	tm := NewTracingMiddleware(tracer)

	var capturedTraceID string
	var capturedDims map[string]string
	next := func(ctx *fasthttp.RequestCtx) {
		traceID, _ := ctx.UserValue(schemas.BifrostContextKeyTraceID).(string)
		capturedTraceID = traceID
		if trace := store.GetTrace(traceID); trace != nil {
			if dims, ok := trace.Attributes[schemas.TraceAttrDimensions].(map[string]string); ok {
				capturedDims = dims
			}
		}
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/openai/v1/chat/completions")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("x-bf-dim-customer_id", "acme")
	ctx.Request.Header.Set("x-bf-dim-environment", "prod")
	ctx.Request.Header.Set("x-bf-dim-method", "should-be-skipped")
	ctx.Request.Header.Set("x-bf-dim-path", "should-be-skipped")

	tm.Middleware()(next)(ctx)

	if capturedTraceID == "" {
		t.Fatal("middleware did not set a trace ID")
	}
	if capturedDims == nil {
		t.Fatal("trace.Attributes[bifrost.dimensions] was missing")
	}
	if got := capturedDims["customer_id"]; got != "acme" {
		t.Errorf("dims[customer_id] = %v, want %q", got, "acme")
	}
	if got := capturedDims["environment"]; got != "prod" {
		t.Errorf("dims[environment] = %v, want %q", got, "prod")
	}
	// Reserved suffixes stay in the nested map for connectors; OTEL export
	// skips them so they never become child-span attributes.
	if _, ok := capturedDims["method"]; !ok {
		t.Error("expected reserved dim 'method' to be stored on TraceAttrDimensions")
	}
	if _, ok := capturedDims["path"]; !ok {
		t.Error("expected reserved dim 'path' to be stored on TraceAttrDimensions")
	}
}

func TestCollectDimensionHeaders(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("X-BF-Dim-Environment", "prod")
	ctx.Request.Header.Set("x-bf-dim-team", "ml")
	ctx.Request.Header.Set("x-bf-dim-", "ignored")  // empty dimension name
	ctx.Request.Header.Set("x-request-id", "req-1") // non-dimension header

	dims := collectDimensionHeaders(ctx)
	if len(dims) != 2 {
		t.Fatalf("collectDimensionHeaders() = %v, want 2 entries", dims)
	}
	if dims["environment"] != "prod" || dims["team"] != "ml" {
		t.Errorf("collectDimensionHeaders() = %v, want environment=prod team=ml", dims)
	}

	if got := collectDimensionHeaders(&fasthttp.RequestCtx{}); got != nil {
		t.Errorf("collectDimensionHeaders(no dims) = %v, want nil", got)
	}
	if got := collectDimensionHeaders(nil); got != nil {
		t.Errorf("collectDimensionHeaders(nil) = %v, want nil", got)
	}
}

// TestTracingMiddleware_SetsCorrelationHeaders asserts that every traced response
// carries x-bifrost-request-id, x-bifrost-trace-id and the deprecated x-request-id so
// callers can pivot a request into its logs and trace in Grafana/Tempo/Loki (BF-1041).
func TestTracingMiddleware_SetsCorrelationHeaders(t *testing.T) {
	SetLogger(&mockLogger{})

	store := tracing.NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := tracing.NewTracer(store, nil, nil)
	defer tracer.Stop()
	mw := NewTracingMiddleware(tracer).Middleware()

	newCtx := func() *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/openai/v1/chat/completions")
		ctx.Request.Header.SetMethod("POST")
		return ctx
	}

	t.Run("generates request id when absent", func(t *testing.T) {
		ctx := newCtx()
		mw(func(*fasthttp.RequestCtx) {})(ctx)

		if got := string(ctx.Response.Header.Peek("x-bifrost-trace-id")); got == "" {
			t.Error("expected x-bifrost-trace-id response header to be set")
		}
		got := string(ctx.Response.Header.Peek("x-bifrost-request-id"))
		if got == "" {
			t.Error("expected x-bifrost-request-id response header to be set")
		}
		if legacy := string(ctx.Response.Header.Peek("x-request-id")); legacy != got {
			t.Errorf("x-request-id = %q, want the generated request id %q", legacy, got)
		}
	})

	t.Run("echoes caller-supplied request id", func(t *testing.T) {
		ctx := newCtx()
		ctx.Request.Header.Set("x-request-id", "req-abc-123")
		mw(func(*fasthttp.RequestCtx) {})(ctx)

		if got := string(ctx.Response.Header.Peek("x-bifrost-request-id")); got != "req-abc-123" {
			t.Errorf("x-bifrost-request-id = %q, want req-abc-123", got)
		}
		if got := string(ctx.Response.Header.Peek("x-request-id")); got != "req-abc-123" {
			t.Errorf("x-request-id = %q, want req-abc-123", got)
		}
		if got := string(ctx.Response.Header.Peek("x-bifrost-trace-id")); got == "" {
			t.Error("expected x-bifrost-trace-id response header to be set")
		}
	})

	// An upstream that answers with its own x-request-id (OpenAI does) takes over the deprecated
	// header, as it always has. x-bifrost-request-id and x-bifrost-trace-id stay this gateway's,
	// even against a chained upstream Bifrost that sends its own.
	t.Run("provider headers never replace the gateway's correlation headers", func(t *testing.T) {
		ctx := newCtx()
		ctx.Request.Header.Set("x-request-id", "req-abc-123")
		mw(func(c *fasthttp.RequestCtx) {
			lib.ForwardProviderResponseHeaders(c, map[string]string{
				"X-Request-Id":         "req_upstream",
				"X-Bifrost-Request-Id": "upstream-hop",
				"X-Bifrost-Trace-Id":   "upstream-trace",
			})
		})(ctx)

		if got := string(ctx.Response.Header.Peek("x-bifrost-request-id")); got != "req-abc-123" {
			t.Errorf("x-bifrost-request-id = %q, want req-abc-123", got)
		}
		if got := string(ctx.Response.Header.Peek("x-bifrost-trace-id")); got == "" || got == "upstream-trace" {
			t.Errorf("x-bifrost-trace-id = %q, want this gateway's trace id", got)
		}
		if got := string(ctx.Response.Header.Peek("x-request-id")); got != "req_upstream" {
			t.Errorf("x-request-id = %q, want the provider's req_upstream", got)
		}
	})

	t.Run("headers survive the error path", func(t *testing.T) {
		ctx := newCtx()
		mw(func(c *fasthttp.RequestCtx) {
			SendError(c, fasthttp.StatusBadGateway, "boom")
		})(ctx)

		if ctx.Response.StatusCode() != fasthttp.StatusBadGateway {
			t.Fatalf("status = %d, want %d", ctx.Response.StatusCode(), fasthttp.StatusBadGateway)
		}
		if got := string(ctx.Response.Header.Peek("x-bifrost-trace-id")); got == "" {
			t.Error("expected x-bifrost-trace-id to survive the error path")
		}
		if got := string(ctx.Response.Header.Peek("x-request-id")); got == "" {
			t.Error("expected x-request-id to survive the error path")
		}
		if got := string(ctx.Response.Header.Peek("x-bifrost-request-id")); got == "" {
			t.Error("expected x-bifrost-request-id to survive the error path")
		}
	})
}

// captureLogEvent records the structured string and int fields emitted on the access
// log so a test can assert which correlation keys and status were written.
type captureLogEvent struct {
	strFields map[string]string
	intFields map[string]int
}

func (c *captureLogEvent) Str(key, val string) schemas.LogEventBuilder {
	c.strFields[key] = val
	return c
}
func (c *captureLogEvent) Int(key string, val int) schemas.LogEventBuilder {
	c.intFields[key] = val
	return c
}
func (c *captureLogEvent) Int64(string, int64) schemas.LogEventBuilder { return c }
func (c *captureLogEvent) Send()                                       {}

type captureLogger struct {
	mockLogger
	events []*captureLogEvent
	errors []string
	debugs []string
}

func (l *captureLogger) Debug(format string, args ...any) {
	l.debugs = append(l.debugs, fmt.Sprintf(format, args...))
}

func (l *captureLogger) Error(format string, args ...any) {
	l.errors = append(l.errors, fmt.Sprintf(format, args...))
}

func (l *captureLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	e := &captureLogEvent{strFields: map[string]string{}, intFields: map[string]int{}}
	l.events = append(l.events, e)
	return e
}

// TestTracingMiddleware_AccessLogIncludesRequestID asserts the stdout access log
// carries both trace_id and request_id, so Loki can index on either (BF-1041).
func TestTracingMiddleware_AccessLogIncludesRequestID(t *testing.T) {
	logger := &captureLogger{}
	SetLogger(logger)
	defer SetLogger(&mockLogger{})

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		AllowedOrigins: []string{},
	}})
	cors := NewCorsMiddleware(config).Middleware()

	store := tracing.NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := tracing.NewTracer(store, nil, nil)
	defer tracer.Stop()
	tm := NewTracingMiddleware(tracer).Middleware()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/openai/v1/chat/completions")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("x-request-id", "req-xyz")

	// CORS owns the access-log defer and wraps TracingMiddleware, so the trace_id
	// UserValue and x-request-id header set by tracing are visible when it runs.
	cors(tm(func(*fasthttp.RequestCtx) {}))(ctx)

	if len(logger.events) != 1 {
		t.Fatalf("access log events = %d, want 1", len(logger.events))
	}
	fields := logger.events[0].strFields
	if got := fields["request_id"]; got != "req-xyz" {
		t.Errorf("access log request_id = %q, want req-xyz", got)
	}
	if got := fields["trace_id"]; got == "" {
		t.Error("expected access log to include a non-empty trace_id")
	}
}

// fakePreAuthPlugin is a minimal HTTPTransportPlugin whose pre-auth hook is supplied per test;
// the remaining transport hooks are inert unless postHook is set.
type fakePreAuthPlugin struct {
	name     string
	hook     func(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error)
	postHook func(resp *schemas.HTTPResponse)
}

func (p *fakePreAuthPlugin) GetName() string { return p.name }

func (p *fakePreAuthPlugin) Cleanup() error { return nil }

func (p *fakePreAuthPlugin) HTTPTransportPreAuthHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return p.hook(ctx, req)
}

func (p *fakePreAuthPlugin) HTTPTransportPreHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

func (p *fakePreAuthPlugin) HTTPTransportPostHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	if p.postHook != nil {
		p.postHook(resp)
	}
	return nil
}

func (p *fakePreAuthPlugin) HTTPTransportResponseHeadersHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
	return nil
}

func (p *fakePreAuthPlugin) HTTPTransportStreamChunkHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

// preAuthTestConfig builds a Config whose transport plugin cache holds the given plugins.
func preAuthTestConfig(plugins ...schemas.HTTPTransportPlugin) *lib.Config {
	config := &lib.Config{}
	config.HTTPTransportPlugins.Store(&plugins)
	return config
}

// preAuthTestCtx builds a request context carrying a body, so tests can assert the body is
// neither delivered to the hook nor disturbed by the phase.
func preAuthTestCtx() *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.Header.SetMethod("POST")
	req.SetRequestURI("/v1/chat/completions?stream=false")
	req.SetBodyString(`{"model":"gpt-4"}`)
	// Init rather than a zero value: the middleware derives a BifrostContext from the
	// request context, and Done() panics on an uninitialized RequestCtx.
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	return ctx
}

// TestTransportPreAuthInterceptorMiddleware_HeaderVisibleToNext asserts the whole point of the
// phase: a credential a plugin writes is on the request before the next middleware runs.
func TestTransportPreAuthInterceptorMiddleware_HeaderVisibleToNext(t *testing.T) {
	config := preAuthTestConfig(&fakePreAuthPlugin{
		name: "vk-injector",
		hook: func(_ *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			req.Headers["x-bf-vk"] = "sk-bf-injected"
			req.Query["injected"] = "yes"
			return nil, nil
		},
	})

	var seenVK, seenQuery string
	handler := TransportPreAuthInterceptorMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		seenVK = string(ctx.Request.Header.Peek("x-bf-vk"))
		seenQuery = string(ctx.Request.URI().QueryArgs().Peek("injected"))
	})

	ctx := preAuthTestCtx()
	handler(ctx)

	if seenVK != "sk-bf-injected" {
		t.Errorf("expected next middleware to see the injected virtual key, got %q", seenVK)
	}
	if seenQuery != "yes" {
		t.Errorf("expected next middleware to see the injected query param, got %q", seenQuery)
	}
}

// TestTransportPreAuthInterceptorMiddleware_DeletionsReachNext asserts that a header or query
// parameter a plugin removes is gone from the request the next middleware sees, whatever case
// the plugin used for its name, and that a header it re-adds under a new case keeps the new
// value.
func TestTransportPreAuthInterceptorMiddleware_DeletionsReachNext(t *testing.T) {
	config := preAuthTestConfig(&fakePreAuthPlugin{
		name: "credential-stripper",
		hook: func(_ *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			for key := range req.Headers {
				switch strings.ToLower(key) {
				case "x-bf-vk", "authorization":
					delete(req.Headers, key)
				case "x-team":
					delete(req.Headers, key)
					req.Headers["x-team"] = "rewritten"
				}
			}
			delete(req.Query, "debug")
			return nil, nil
		},
	})

	var seenVK, seenAuth, seenTeam, seenDebug, seenStream string
	var hasVK, hasAuth, hasDebug bool
	handler := TransportPreAuthInterceptorMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		seenVK = string(ctx.Request.Header.Peek("x-bf-vk"))
		seenAuth = string(ctx.Request.Header.Peek("Authorization"))
		hasVK = ctx.Request.Header.Peek("x-bf-vk") != nil
		hasAuth = ctx.Request.Header.Peek("Authorization") != nil
		seenTeam = string(ctx.Request.Header.Peek("X-Team"))
		seenDebug = string(ctx.Request.URI().QueryArgs().Peek("debug"))
		hasDebug = ctx.Request.URI().QueryArgs().Has("debug")
		seenStream = string(ctx.Request.URI().QueryArgs().Peek("stream"))
	})

	ctx := preAuthTestCtx()
	ctx.Request.Header.Set("X-Bf-Vk", "sk-bf-client")
	ctx.Request.Header.Set("Authorization", "Bearer client")
	ctx.Request.Header.Set("X-Team", "original")
	ctx.Request.URI().QueryArgs().Set("debug", "1")
	handler(ctx)

	if hasVK || hasAuth {
		t.Errorf("expected removed headers to be gone, got x-bf-vk=%q authorization=%q", seenVK, seenAuth)
	}
	if hasDebug {
		t.Errorf("expected removed query param to be gone, got debug=%q", seenDebug)
	}
	if seenTeam != "rewritten" {
		t.Errorf("expected the re-added header to keep the plugin's value, got %q", seenTeam)
	}
	if seenStream != "false" {
		t.Errorf("expected untouched query params to stay, got stream=%q", seenStream)
	}
}

// TestTransportPostHooksApplyHeaderDeletions asserts that a response header a post hook removes
// is gone from the response, while headers it left alone stay.
func TestTransportPostHooksApplyHeaderDeletions(t *testing.T) {
	plugins := []schemas.HTTPTransportPlugin{&fakePreAuthPlugin{
		name: "header-stripper",
		postHook: func(resp *schemas.HTTPResponse) {
			for key := range resp.Headers {
				if strings.EqualFold(key, "x-internal-route") {
					delete(resp.Headers, key)
				}
			}
		},
	}}
	ctx := preAuthTestCtx()
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.Response.Header.Set("X-Internal-Route", "pool-7")
	ctx.Response.Header.Set("X-Request-Id", "req-1")
	ctx.SetBodyString(`{"ok":true}`)

	if err := runTransportPostHooks(ctx, plugins, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), true); err != nil {
		t.Fatalf("post hooks: %v", err)
	}
	if v := ctx.Response.Header.Peek("X-Internal-Route"); v != nil {
		t.Errorf("expected the removed response header to be gone, got %q", v)
	}
	if v := string(ctx.Response.Header.Peek("X-Request-Id")); v != "req-1" {
		t.Errorf("expected untouched response header to stay, got %q", v)
	}
	if string(ctx.Response.Body()) != `{"ok":true}` {
		t.Errorf("expected the body to stay, got %q", ctx.Response.Body())
	}
}

// TestTransportPostHooksRemovedContentTypeStaysOff pins that a post hook removing Content-Type
// from a response with a body sends no Content-Type, rather than fasthttp's default, and that a
// response whose Content-Type was kept still sends it.
func TestTransportPostHooksRemovedContentTypeStaysOff(t *testing.T) {
	for _, remove := range []bool{true, false} {
		plugins := []schemas.HTTPTransportPlugin{&fakePreAuthPlugin{
			name: "content-type-stripper",
			postHook: func(resp *schemas.HTTPResponse) {
				if !remove {
					return
				}
				for key := range resp.Headers {
					if strings.EqualFold(key, "content-type") {
						delete(resp.Headers, key)
					}
				}
			},
		}}
		ctx := preAuthTestCtx()
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetContentType("application/json")
		ctx.SetBodyString(`{"ok":true}`)
		if err := runTransportPostHooks(ctx, plugins, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), true); err != nil {
			t.Fatalf("post hooks: %v", err)
		}
		wire := strings.ToLower(ctx.Response.String())
		if remove && strings.Contains(wire, "content-type:") {
			t.Errorf("a removed Content-Type was sent anyway:\n%s", ctx.Response.String())
		}
		if !remove && !strings.Contains(wire, "content-type: application/json") {
			t.Errorf("a kept Content-Type was not sent:\n%s", ctx.Response.String())
		}
	}
}

// TestTransportPreAuthInterceptorMiddleware_BodyIsModifiable asserts the pre-auth phase carries
// the same request shape as the post-auth phase: the hook reads the body and its rewrite lands on
// the request, so a hook can move between the two phases by renaming.
func TestTransportPreAuthInterceptorMiddleware_BodyIsModifiable(t *testing.T) {
	var hookSawBody string
	config := preAuthTestConfig(&fakePreAuthPlugin{
		name: "body-rewriter",
		hook: func(_ *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			hookSawBody = string(req.Body)
			req.Body = []byte(`{"model":"rewritten"}`)
			return nil, nil
		},
	})

	var handlerBody string
	handler := TransportPreAuthInterceptorMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		handlerBody = string(ctx.Request.Body())
	})

	ctx := preAuthTestCtx()
	handler(ctx)

	if hookSawBody != `{"model":"gpt-4"}` {
		t.Errorf("expected the pre-auth hook to receive the request body, got %q", hookSawBody)
	}
	if handlerBody != `{"model":"rewritten"}` {
		t.Errorf("expected the rewritten body to reach the handler, got %q", handlerBody)
	}
}

// TestTransportPreAuthInterceptorMiddleware_ShortCircuitResponse asserts a plugin can answer the
// request itself, and that authentication and the handler never run.
func TestTransportPreAuthInterceptorMiddleware_ShortCircuitResponse(t *testing.T) {
	config := preAuthTestConfig(&fakePreAuthPlugin{
		name: "denier",
		hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			return &schemas.HTTPResponse{
				StatusCode: fasthttp.StatusUnauthorized,
				Headers:    map[string]string{"WWW-Authenticate": "Bearer"},
				Body:       []byte("denied"),
			}, nil
		},
	})

	nextCalled := false
	handler := TransportPreAuthInterceptorMiddleware(config)(func(_ *fasthttp.RequestCtx) {
		nextCalled = true
	})

	ctx := preAuthTestCtx()
	handler(ctx)

	if nextCalled {
		t.Error("expected the chain to stop at the short-circuiting plugin")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Errorf("expected status %d, got %d", fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	}
	if got := string(ctx.Response.Body()); got != "denied" {
		t.Errorf("expected the plugin's body, got %q", got)
	}
}

// TestTransportPreAuthInterceptorMiddleware_PluginError asserts a hook error fails the request
// rather than letting it continue unauthenticated.
func TestTransportPreAuthInterceptorMiddleware_PluginError(t *testing.T) {
	config := preAuthTestConfig(&fakePreAuthPlugin{
		name: "broken",
		hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			return nil, context.DeadlineExceeded
		},
	})

	nextCalled := false
	handler := TransportPreAuthInterceptorMiddleware(config)(func(_ *fasthttp.RequestCtx) {
		nextCalled = true
	})

	ctx := preAuthTestCtx()
	handler(ctx)

	if nextCalled {
		t.Error("expected the chain to stop after a plugin error")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	}
}

// TestTransportPreAuthInterceptorMiddleware_PathMutationRejected asserts routing cannot be
// rewritten from the pre-auth phase — the request is failed rather than served on a path the
// router never matched.
func TestTransportPreAuthInterceptorMiddleware_PathMutationRejected(t *testing.T) {
	SetLogger(&mockLogger{})
	config := preAuthTestConfig(&fakePreAuthPlugin{
		name: "rerouter",
		hook: func(_ *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			req.Path = "/v1/embeddings"
			return nil, nil
		},
	})

	nextCalled := false
	handler := TransportPreAuthInterceptorMiddleware(config)(func(_ *fasthttp.RequestCtx) {
		nextCalled = true
	})

	ctx := preAuthTestCtx()
	handler(ctx)

	if nextCalled {
		t.Error("expected the chain to stop after a rejected path mutation")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusConflict {
		t.Errorf("expected status %d, got %d", fasthttp.StatusConflict, ctx.Response.StatusCode())
	}
}

// TestTransportPreAuthInterceptorMiddleware_NoPlugins asserts the phase is a pass-through when
// nothing implements the hook, which is the common case.
func TestTransportPreAuthInterceptorMiddleware_NoPlugins(t *testing.T) {
	nextCalled := false
	handler := TransportPreAuthInterceptorMiddleware(preAuthTestConfig())(func(_ *fasthttp.RequestCtx) {
		nextCalled = true
	})

	ctx := preAuthTestCtx()
	handler(ctx)

	if !nextCalled {
		t.Error("expected the request to pass straight through when no plugin implements the hook")
	}
}

// fakeBodyPlugin is an HTTPTransportPlugin whose pre-auth and pre hooks are supplied per test,
// so one plugin can drive either transport phase.
type fakeBodyPlugin struct {
	preAuth func(req *schemas.HTTPRequest)
	pre     func(req *schemas.HTTPRequest)
}

func (p *fakeBodyPlugin) GetName() string { return "body-plugin" }

func (p *fakeBodyPlugin) Cleanup() error { return nil }

func (p *fakeBodyPlugin) HTTPTransportPreAuthHook(_ *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	if p.preAuth != nil {
		p.preAuth(req)
	}
	return nil, nil
}

func (p *fakeBodyPlugin) HTTPTransportPreHook(_ *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	if p.pre != nil {
		p.pre(req)
	}
	return nil, nil
}

func (p *fakeBodyPlugin) HTTPTransportPostHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponse) error {
	return nil
}

func (p *fakeBodyPlugin) HTTPTransportResponseHeadersHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
	return nil
}

func (p *fakeBodyPlugin) HTTPTransportStreamChunkHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

// bodyTestPhases runs a body test through both transport phases that expose the request body.
var bodyTestPhases = []struct {
	name       string
	middleware func(*lib.Config) schemas.BifrostHTTPMiddleware
	plugin     func(hook func(req *schemas.HTTPRequest)) *fakeBodyPlugin
}{
	{"pre-auth", TransportPreAuthInterceptorMiddleware, func(hook func(req *schemas.HTTPRequest)) *fakeBodyPlugin {
		return &fakeBodyPlugin{preAuth: hook}
	}},
	{"pre-hook", TransportInterceptorMiddleware, func(hook func(req *schemas.HTTPRequest)) *fakeBodyPlugin {
		return &fakeBodyPlugin{pre: hook}
	}},
}

// multipartUploadTestRequest returns a raw Files API upload carrying a fileSize-byte file.
func multipartUploadTestRequest(tb testing.TB, fileSize int) []byte {
	tb.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if err := w.WriteField("purpose", "batch"); err != nil {
		tb.Fatal(err)
	}
	part, err := w.CreateFormFile("file", "batch.jsonl")
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("a"), fileSize)); err != nil {
		tb.Fatal(err)
	}
	if err := w.Close(); err != nil {
		tb.Fatal(err)
	}
	head := fmt.Sprintf("POST /v1/files HTTP/1.1\r\nHost: bifrost\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n", w.FormDataContentType(), body.Len())
	return append([]byte(head), body.Bytes()...)
}

// multipartUploadTestCtx reads raw the way the server does, so the multipart form is parsed
// while reading and a file over fasthttp's 16 MB in-memory limit lands in a temp file.
func multipartUploadTestCtx(tb testing.TB, raw []byte) *fasthttp.RequestCtx {
	tb.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&fasthttp.Request{}, nil, nil)
	if err := ctx.Request.Read(bufio.NewReader(bytes.NewReader(raw))); err != nil {
		tb.Fatal(err)
	}
	return ctx
}

// TestTransportInterceptorMiddleware_MultipartBodyNotCopied pins the Files API upload fix: with a
// transport plugin loaded, a multipart body must not be copied into HTTPRequest.Body or written
// back, so the handler finds the form fasthttp parsed while reading, its large file still in a
// temp file. Before the fix the body was rebuilt in memory, copied, and written back, which
// deleted the temp file and made the handler parse the whole file again in memory.
func TestTransportInterceptorMiddleware_MultipartBodyNotCopied(t *testing.T) {
	const fileSize = 17 << 20 // over fasthttp's 16 MB in-memory limit, so it goes to a temp file
	raw := multipartUploadTestRequest(t, fileSize)
	for _, phase := range bodyTestPhases {
		t.Run(phase.name, func(t *testing.T) {
			var pluginBodyLen int
			config := preAuthTestConfig(phase.plugin(func(req *schemas.HTTPRequest) {
				pluginBodyLen = len(req.Body)
			}))
			ctx := multipartUploadTestCtx(t, raw)
			defer ctx.Request.Reset()
			parsed, err := ctx.Request.MultipartForm()
			if err != nil {
				t.Fatal(err)
			}

			var handlerForm *multipart.Form
			var fileOnDisk bool
			phase.middleware(config)(func(ctx *fasthttp.RequestCtx) {
				form, err := ctx.MultipartForm()
				if err != nil {
					t.Errorf("handler could not read the multipart form: %v", err)
					return
				}
				handlerForm = form
				f, err := form.File["file"][0].Open()
				if err != nil {
					t.Errorf("handler could not open the uploaded file: %v", err)
					return
				}
				defer f.Close()
				_, fileOnDisk = f.(*os.File)
			})(ctx)

			if pluginBodyLen != 0 {
				t.Errorf("plugin got a %d-byte copy of the multipart body in req.Body, want none", pluginBodyLen)
			}
			if handlerForm != parsed {
				t.Error("handler got a re-parsed multipart form, want the one fasthttp parsed while reading the request")
			}
			if !fileOnDisk {
				t.Error("handler read the uploaded file from memory, want it still in its temp file")
			}
		})
	}
}

// TestTransportInterceptorMiddleware_MultipartBodySourceReadable asserts plugins still see a
// multipart body: through req.BodySource, as a stream of the whole form, in both phases.
func TestTransportInterceptorMiddleware_MultipartBodySourceReadable(t *testing.T) {
	const fileSize = 17 << 20
	raw := multipartUploadTestRequest(t, fileSize)
	for _, phase := range bodyTestPhases {
		t.Run(phase.name, func(t *testing.T) {
			var purpose string
			var gotFileSize int64
			var readErr error
			config := preAuthTestConfig(phase.plugin(func(req *schemas.HTTPRequest) {
				if req.BodySource == nil {
					readErr = errors.New("req.BodySource is nil")
					return
				}
				rc, err := req.BodySource.Open()
				if err != nil {
					readErr = err
					return
				}
				defer rc.Close()
				form, err := multipart.NewReader(rc, string(ctxBoundary(req))).ReadForm(1 << 20)
				if err != nil {
					readErr = err
					return
				}
				defer form.RemoveAll()
				purpose = form.Value["purpose"][0]
				gotFileSize = form.File["file"][0].Size
			}))
			ctx := multipartUploadTestCtx(t, raw)
			defer ctx.Request.Reset()
			phase.middleware(config)(func(*fasthttp.RequestCtx) {})(ctx)

			if readErr != nil {
				t.Fatalf("plugin could not read the multipart body: %v", readErr)
			}
			if purpose != "batch" || gotFileSize != fileSize {
				t.Errorf("plugin read purpose=%q file size=%d, want purpose=batch file size=%d", purpose, gotFileSize, fileSize)
			}
		})
	}
}

// ctxBoundary returns the multipart boundary from a transport request's Content-Type header.
func ctxBoundary(req *schemas.HTTPRequest) string {
	_, params, _ := mime.ParseMediaType(req.CaseInsensitiveHeaderLookup("Content-Type"))
	return params["boundary"]
}

// TestTransportInterceptorMiddleware_MultipartBodySetByPluginApplied asserts a plugin can still
// replace a multipart body: setting req.Body writes it over the request.
func TestTransportInterceptorMiddleware_MultipartBodySetByPluginApplied(t *testing.T) {
	raw := multipartUploadTestRequest(t, 1024)
	for _, phase := range bodyTestPhases {
		t.Run(phase.name, func(t *testing.T) {
			config := preAuthTestConfig(phase.plugin(func(req *schemas.HTTPRequest) {
				req.Body = []byte("replaced")
			}))
			ctx := multipartUploadTestCtx(t, raw)
			defer ctx.Request.Reset()
			var handlerBody string
			phase.middleware(config)(func(ctx *fasthttp.RequestCtx) {
				handlerBody = string(ctx.Request.Body())
			})(ctx)
			if handlerBody != "replaced" {
				t.Errorf("handler body = %q, want the plugin's replacement", handlerBody)
			}
		})
	}
}

// TestTransportInterceptorMiddleware_MultipartReplacedFormReachesPassthrough asserts that when a
// plugin reads a multipart body (which parses and caches form A) and then replaces it with form B,
// the passthrough route parses B: the cached form A is dropped with the body it came from. B's
// value types are read from its bytes. On a passthrough route (marked, as the router registers it)
// form A is the passthrough parse Bifrost owns, so replacing it also removes its temp files.
func TestTransportInterceptorMiddleware_MultipartReplacedFormReachesPassthrough(t *testing.T) {
	raw := multipartUploadTestRequest(t, 1024)
	head, upload, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	boundary := ""
	for _, line := range strings.Split(string(head), "\r\n") {
		if v, ok := strings.CutPrefix(line, "Content-Type: "); ok {
			_, params, _ := mime.ParseMediaType(v)
			boundary = params["boundary"]
		}
	}
	var replacement bytes.Buffer
	w := multipart.NewWriter(&replacement)
	if err := w.SetBoundary(boundary); err != nil {
		t.Fatal(err)
	}
	w.WriteField("purpose", "assistants") //nolint:errcheck
	part, _ := w.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="mask"`}, "Content-Type": {"application/octet-stream"}})
	part.Write([]byte("replaced mask bytes")) //nolint:errcheck
	w.Close()                                 //nolint:errcheck

	for _, phase := range bodyTestPhases {
		for _, streamed := range []bool{true, false} {
			for _, marked := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/streamed=%v/passthrough-route=%v", phase.name, streamed, marked), func(t *testing.T) {
					var readFormA string
					config := preAuthTestConfig(phase.plugin(func(req *schemas.HTTPRequest) {
						rc, err := req.BodySource.Open()
						if err != nil {
							t.Errorf("open body: %v", err)
							return
						}
						a, _ := io.ReadAll(rc)
						rc.Close()
						readFormA = string(a)
						req.Body = replacement.Bytes()
					}))
					var ctx *fasthttp.RequestCtx
					if streamed {
						ctx = &fasthttp.RequestCtx{}
						ctx.Init(&fasthttp.Request{}, nil, nil)
						ctx.Request.Header.SetMethod(fasthttp.MethodPost)
						ctx.Request.SetRequestURI("/openai_passthrough/v1/files")
						ctx.Request.Header.SetContentType("multipart/form-data; boundary=" + boundary)
						ctx.Request.SetBodyStream(bytes.NewReader(upload), len(upload))
					} else {
						ctx = multipartUploadTestCtx(t, raw)
					}
					defer ctx.Request.Reset()
					var form *multipart.Form
					var types map[string][]string
					var formErr error
					chain := phase.middleware(config)(func(ctx *fasthttp.RequestCtx) {
						form, types, formErr = lib.PassthroughMultipartForm(ctx)
					})
					if marked {
						chain = lib.MarkPassthroughRoute(chain)
					}
					chain(ctx)
					if !strings.Contains(readFormA, "batch") {
						t.Fatalf("the plugin did not read form A: %q", readFormA)
					}
					if formErr != nil {
						t.Fatalf("passthrough form after the plugin replaced the body: %v", formErr)
					}
					if got := form.Value["purpose"]; len(got) != 1 || got[0] != "assistants" {
						t.Errorf("passthrough got purpose %q, want the replacement's %q (form A was still cached)", got, "assistants")
					}
					if len(form.File["file"]) != 0 {
						t.Errorf("passthrough still sees form A's file part")
					}
					if got := types["mask"]; len(got) != 1 || got[0] != "application/octet-stream" {
						t.Errorf("replacement value types = %v, want mask typed application/octet-stream", types)
					}
				})
			}
		}
	}
}

// TestTransportInterceptorMiddleware_MultipartReplacedWithJSONNotRebuilt asserts that when a plugin
// turns a multipart upload into a JSON request (new Content-Type and a new Body together), the
// write-back applies the replacement without rebuilding the upload. The write-back decided by the
// body mode after the plugin's headers were applied, saw JSON, and compared against
// ctx.Request.Body(), which re-marshals the parsed 17 MB form in memory just to be discarded.
func TestTransportInterceptorMiddleware_MultipartReplacedWithJSONNotRebuilt(t *testing.T) {
	const fileSize = 17 << 20
	raw := multipartUploadTestRequest(t, fileSize)
	for _, phase := range bodyTestPhases {
		t.Run(phase.name, func(t *testing.T) {
			config := preAuthTestConfig(phase.plugin(func(req *schemas.HTTPRequest) {
				req.Headers["Content-Type"] = "application/json"
				req.Body = []byte(`{"model":"gpt-4o"}`)
			}))
			ctx := multipartUploadTestCtx(t, raw)
			defer ctx.Request.Reset()
			var handlerBody, handlerType string
			handler := phase.middleware(config)(func(ctx *fasthttp.RequestCtx) {
				handlerBody = string(ctx.Request.Body())
				handlerType = string(ctx.Request.Header.ContentType())
			})

			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			handler(ctx)
			runtime.ReadMemStats(&after)

			if handlerBody != `{"model":"gpt-4o"}` || handlerType != "application/json" {
				t.Fatalf("handler got Content-Type %q body %q, want the plugin's JSON replacement", handlerType, handlerBody)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
				t.Errorf("replacing a %d-byte upload allocated %d bytes; the write-back must not rebuild the original form", fileSize, allocated)
			}
		})
	}
}

// TestTransportInterceptorMiddleware_InPlaceBodyEditApplied asserts the write-back still catches
// a plugin that edits req.Body in place rather than assigning a new slice: the body is written
// back when its bytes differ, not when the slice header does.
func TestTransportInterceptorMiddleware_InPlaceBodyEditApplied(t *testing.T) {
	for _, phase := range bodyTestPhases {
		t.Run(phase.name, func(t *testing.T) {
			config := preAuthTestConfig(phase.plugin(func(req *schemas.HTTPRequest) {
				copy(req.Body[len(`{"model":"`):], "GPT")
			}))
			var handlerBody string
			phase.middleware(config)(func(ctx *fasthttp.RequestCtx) {
				handlerBody = string(ctx.Request.Body())
			})(preAuthTestCtx())
			if handlerBody != `{"model":"GPT-4"}` {
				t.Errorf("handler body = %q, want the in-place edit applied", handlerBody)
			}
		})
	}
}

type fakeResponseHeadersPlugin struct {
	name     string
	hook     func(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error
	preHook  func(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error)    // optional
	postHook func(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error // optional
}

func (p *fakeResponseHeadersPlugin) GetName() string { return p.name }

func (p *fakeResponseHeadersPlugin) Cleanup() error { return nil }

func (p *fakeResponseHeadersPlugin) HTTPTransportResponseHeadersHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
	return p.hook(ctx, req, resp)
}

func (p *fakeResponseHeadersPlugin) HTTPTransportPreAuthHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

func (p *fakeResponseHeadersPlugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	if p.preHook == nil {
		return nil, nil
	}
	return p.preHook(ctx, req)
}

func (p *fakeResponseHeadersPlugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	if p.postHook == nil {
		return nil
	}
	return p.postHook(ctx, req, resp)
}

func (p *fakeResponseHeadersPlugin) HTTPTransportStreamChunkHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

func responseHeadersTestConfig(t *testing.T, plugins ...schemas.BasePlugin) *lib.Config {
	t.Helper()
	config := &lib.Config{}
	for _, plugin := range plugins {
		if err := config.ReloadPlugin(plugin); err != nil {
			t.Fatalf("register response-headers plugin: %v", err)
		}
	}
	return config
}

// TestTransportRealtimeTurnMetadata verifies the actual HTTP plugin middleware
// exposes opt-in metadata to the session snapshot while excluding ordinary values.
func TestTransportRealtimeTurnMetadata(t *testing.T) {
	type metadataKey uint8
	const userKey metadataKey = 0
	const requestOnlyKey metadataKey = 1
	const preAuthKey metadataKey = 2
	preAuthPlugin := &fakePreAuthPlugin{
		name: "realtime-pre-auth-metadata",
		hook: func(ctx *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			ctx.SetValueForRealtimeTurns(preAuthKey, "pre-auth")
			return nil, nil
		},
	}
	plugin := &fakeResponseHeadersPlugin{
		name: "realtime-metadata",
		hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
			return nil
		},
		preHook: func(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
			ctx.SetValueForRealtimeTurns(userKey, req.CaseInsensitiveHeaderLookup("X-Example-User-ID"))
			ctx.SetValue(requestOnlyKey, "request-only")
			return nil, nil
		},
	}
	var snapshot map[any]any
	config := responseHeadersTestConfig(t, preAuthPlugin, plugin)
	handler := TransportPreAuthInterceptorMiddleware(config)(TransportInterceptorMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		snapshot = snapshotRealtimeMiddlewareValues(ctx)
		requestCtx, requestCancel := lib.ConvertToBifrostContext(ctx, testWSHandlerStore{})
		defer requestCancel()
		relay, cancel := newRealtimeRelayContext(requestCtx)
		defer cancel()
		if relay.Value(userKey) != "test-alice" || relay.Value(preAuthKey) != "pre-auth" || relay.Value(requestOnlyKey) != nil {
			t.Fatal("WebRTC relay lost opt-in metadata or inherited request-only values")
		}
	}))
	ctx := preAuthTestCtx()
	ctx.Request.SetRequestURI("/v1/realtime?model=openai/test-model")
	ctx.Request.Header.Set("X-Example-User-ID", "test-alice")
	handler(ctx)
	if snapshot[userKey] != "test-alice" || snapshot[preAuthKey] != "pre-auth" || snapshot[requestOnlyKey] != nil {
		t.Fatalf("session snapshot = %v", snapshot)
	}
}

// TestTransportRealtimeTurnMetadataLaterWrites reconciles pre-auth opt-ins with later writes and clears.
func TestTransportRealtimeTurnMetadataLaterWrites(t *testing.T) {
	type metadataKey uint8
	const userKey metadataKey = 0
	const requestOnlyKey metadataKey = 1
	for _, mode := range []string{"overwrite", "nil", "clear", "untouched"} {
		t.Run(mode, func(t *testing.T) {
			preAuth := &fakePreAuthPlugin{name: "mark", hook: func(ctx *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
				ctx.SetValueForRealtimeTurns(userKey, "pre-auth")
				return nil, nil
			}}
			plugin := &fakeResponseHeadersPlugin{name: "update", hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
				return nil
			}, preHook: func(ctx *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
				switch mode {
				case "overwrite":
					ctx.SetValue(userKey, "transport")
				case "nil":
					ctx.SetValue(userKey, nil)
				case "clear":
					ctx.ClearValue(userKey)
				}
				ctx.SetValue(requestOnlyKey, "request-only")
				return nil, nil
			}}
			config := responseHeadersTestConfig(t, preAuth, plugin)
			called := false
			handler := TransportPreAuthInterceptorMiddleware(config)(TransportInterceptorMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
				called = true
				var want any
				if mode == "overwrite" {
					want = "transport"
				} else if mode == "untouched" {
					want = "pre-auth"
				}
				snapshot := snapshotRealtimeMiddlewareValues(ctx)
				value, exists := snapshot[userKey]
				assert.True(t, exists)
				assert.Equal(t, want, value)
				_, exists = snapshot[requestOnlyKey]
				assert.False(t, exists, "ordinary new keys must stay request-local")
				requestCtx, cancel := lib.ConvertToBifrostContext(ctx, testWSHandlerStore{})
				defer cancel()
				relay, relayCancel := newRealtimeRelayContext(requestCtx)
				defer relayCancel()
				assert.Equal(t, want, relay.Value(userKey))
			}))
			ctx := preAuthTestCtx()
			ctx.Request.SetRequestURI("/v1/realtime?model=openai/test-model")
			handler(ctx)
			assert.True(t, called)
		})
	}
}

func TestTransportResponseHeadersHook_NonStreaming(t *testing.T) {
	var gotStatus int
	var gotPath string
	plugin := &fakeResponseHeadersPlugin{
		name: "response-headers",
		hook: func(_ *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
			gotStatus = resp.StatusCode
			gotPath = req.Path
			resp.DeleteHeader("X-Remove-Me")
			resp.SetHeader("X-Custom-Header", "custom-value")
			resp.SetHeader("Connection", "close")
			resp.SetHeader("Content-Length", "999")
			resp.SetHeader("Transfer-Encoding", "chunked")
			resp.StatusCode = fasthttp.StatusTeapot // Status is intentionally read-only.
			return nil
		},
	}

	handler := TransportInterceptorMiddleware(responseHeadersTestConfig(t, plugin))(func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusCreated)
		ctx.Response.Header.Set("X-Remove-Me", "old")
		ctx.Response.Header.Set("Connection", "keep-alive")
		ctx.SetBodyString("ok")
	})

	ctx := preAuthTestCtx()
	handler(ctx)

	if gotStatus != fasthttp.StatusCreated {
		t.Fatalf("hook status = %d, want %d", gotStatus, fasthttp.StatusCreated)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("hook path = %q, want /v1/chat/completions", gotPath)
	}
	if got := string(ctx.Response.Header.Peek("X-Custom-Header")); got != "custom-value" {
		t.Fatalf("X-Custom-Header = %q, want custom-value", got)
	}
	if got := string(ctx.Response.Header.Peek("X-Remove-Me")); got != "" {
		t.Fatalf("X-Remove-Me = %q, want deleted", got)
	}
	if got := string(ctx.Response.Header.Peek("Connection")); got != "keep-alive" {
		t.Fatalf("Connection = %q, want transport-owned keep-alive", got)
	}
	if got := ctx.Response.Header.ContentLength(); got == 999 {
		t.Fatalf("Content-Length = %d, want transport-owned length", got)
	}
	if got := string(ctx.Response.Header.Peek("Transfer-Encoding")); got != "" {
		t.Fatalf("Transfer-Encoding = %q, want transport-owned (unset)", got)
	}
	if got := ctx.Response.StatusCode(); got != fasthttp.StatusCreated {
		t.Fatalf("status = %d, want read-only status %d", got, fasthttp.StatusCreated)
	}
}

// TestTransportResponseHeadersHook_PreHookShortCircuits asserts responses produced by
// HTTPTransportPreHook (error, short-circuit, rejected rewrite) still run the headers hook.
func TestTransportResponseHeadersHook_PreHookShortCircuits(t *testing.T) {
	SetLogger(&mockLogger{})
	tests := []struct {
		name       string
		preHook    func(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error)
		wantStatus int
	}{
		{
			name: "hook error",
			preHook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
				return nil, context.DeadlineExceeded
			},
			wantStatus: fasthttp.StatusInternalServerError,
		},
		{
			name: "short-circuit response",
			preHook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
				return &schemas.HTTPResponse{StatusCode: fasthttp.StatusTooManyRequests, Headers: map[string]string{}, Body: []byte("slow down")}, nil
			},
			wantStatus: fasthttp.StatusTooManyRequests,
		},
		{
			name: "rejected path rewrite",
			preHook: func(_ *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
				req.Path = "/v1/embeddings"
				return nil, nil
			},
			wantStatus: fasthttp.StatusConflict,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := &fakeResponseHeadersPlugin{
				name:    "pre-hook-short-circuit",
				preHook: tt.preHook,
				hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
					resp.SetHeader("X-Request-Trace", "abc123")
					return nil
				},
			}
			handler := TransportInterceptorMiddleware(responseHeadersTestConfig(t, plugin))(func(_ *fasthttp.RequestCtx) {
				t.Fatal("expected the chain to stop at the pre-hook")
			})
			ctx := preAuthTestCtx()
			handler(ctx)

			if got := ctx.Response.StatusCode(); got != tt.wantStatus {
				t.Fatalf("status = %d, want %d", got, tt.wantStatus)
			}
			if got := string(ctx.Response.Header.Peek("X-Request-Trace")); got != "abc123" {
				t.Fatalf("X-Request-Trace = %q, want abc123", got)
			}
		})
	}
}

// TestTransportResponseHeadersHook_ErrorStopsRemainingHooks asserts a hook error keeps the
// mutations made so far (including the failing plugin's) and skips the remaining plugins.
func TestTransportResponseHeadersHook_ErrorStopsRemainingHooks(t *testing.T) {
	SetLogger(&mockLogger{})
	firstCalled := false
	first := &fakeResponseHeadersPlugin{
		name: "first",
		hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
			firstCalled = true
			resp.SetHeader("X-First", "1")
			return nil
		},
	}
	second := &fakeResponseHeadersPlugin{
		name: "second",
		hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
			resp.SetHeader("X-Second", "1")
			return context.DeadlineExceeded
		},
	}
	third := &fakeResponseHeadersPlugin{
		name: "third",
		hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
			resp.SetHeader("X-Third", "1")
			return nil
		},
	}

	handler := TransportInterceptorMiddleware(responseHeadersTestConfig(t, first, second, third))(func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusOK)
	})
	ctx := preAuthTestCtx()
	handler(ctx)

	if firstCalled {
		t.Fatal("expected hooks after the failing plugin to be skipped")
	}
	if got := string(ctx.Response.Header.Peek("X-Third")); got != "1" {
		t.Fatalf("X-Third = %q, want mutation from a hook before the error", got)
	}
	if got := string(ctx.Response.Header.Peek("X-Second")); got != "1" {
		t.Fatalf("X-Second = %q, want the failing hook's mutation kept", got)
	}
	if got := string(ctx.Response.Header.Peek("X-First")); got != "" {
		t.Fatalf("X-First = %q, want unset", got)
	}
	if got := ctx.Response.StatusCode(); got != fasthttp.StatusOK {
		t.Fatalf("status = %d, want the handler's status", got)
	}
}

// TestTransportResponseHeadersHook_OrderRelativeToPostHook asserts the buffered path runs
// HTTPTransportPostHook before the headers hook, while the streaming path defers it.
func TestTransportResponseHeadersHook_OrderRelativeToPostHook(t *testing.T) {
	tests := []struct {
		name          string
		streaming     bool
		wantPostFirst bool
	}{
		{name: "buffered runs the post-hook first", streaming: false, wantPostFirst: true},
		{name: "streaming defers the post-hook", streaming: true, wantPostFirst: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			var sawPostHeader string
			plugin := &fakeResponseHeadersPlugin{
				name: "ordering",
				postHook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
					calls = append(calls, "post")
					resp.Headers["X-Post"] = "1"
					return nil
				},
				hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
					calls = append(calls, "headers")
					sawPostHeader = resp.Header("X-Post")
					return nil
				},
			}
			handler := TransportInterceptorMiddleware(responseHeadersTestConfig(t, plugin))(func(ctx *fasthttp.RequestCtx) {
				if tt.streaming {
					ctx.SetContentType("text/event-stream")
					ctx.SetUserValue(schemas.BifrostContextKeyDeferTraceCompletion, true)
					ctx.Response.SetBodyStream(bytes.NewReader([]byte("data: ok\n\n")), -1)
					return
				}
				ctx.SetBodyString("ok")
			})
			ctx := preAuthTestCtx()
			handler(ctx)
			defer ctx.Response.CloseBodyStream()

			if tt.wantPostFirst {
				if got := strings.Join(calls, ","); got != "post,headers" {
					t.Fatalf("hook order = %q, want post,headers", got)
				}
				if sawPostHeader != "1" {
					t.Fatalf("headers hook saw X-Post = %q, want the post-hook's header", sawPostHeader)
				}
				return
			}
			if got := strings.Join(calls, ","); got != "headers" {
				t.Fatalf("hook order = %q, want only headers before the stream ends", got)
			}
		})
	}
}

func TestTransportResponseHeadersHook_Streaming(t *testing.T) {
	plugin := &fakeResponseHeadersPlugin{
		name: "stream-response-headers",
		hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
			if got := resp.Header("Content-Type"); got != "text/event-stream" {
				t.Fatalf("Content-Type in hook = %q, want text/event-stream", got)
			}
			resp.SetHeader("X-Streaming-Header", "present-before-first-chunk")
			return nil
		},
	}

	handler := TransportInterceptorMiddleware(responseHeadersTestConfig(t, plugin))(func(ctx *fasthttp.RequestCtx) {
		ctx.SetContentType("text/event-stream")
		ctx.SetUserValue(schemas.BifrostContextKeyDeferTraceCompletion, true)
		ctx.Response.SetBodyStream(bytes.NewReader([]byte("data: ok\n\n")), -1)
	})

	ctx := preAuthTestCtx()
	handler(ctx)
	defer ctx.Response.CloseBodyStream()

	if got := string(ctx.Response.Header.Peek("X-Streaming-Header")); got != "present-before-first-chunk" {
		t.Fatalf("X-Streaming-Header = %q, want present-before-first-chunk", got)
	}
}

func TestTransportResponseHeadersHook_ReverseOrder(t *testing.T) {
	var calls []string
	first := &fakeResponseHeadersPlugin{
		name: "first",
		hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
			calls = append(calls, "first")
			resp.SetHeader("X-Order", "first")
			return nil
		},
	}
	second := &fakeResponseHeadersPlugin{
		name: "second",
		hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
			calls = append(calls, "second")
			resp.SetHeader("X-Order", "second")
			return nil
		},
	}

	handler := TransportInterceptorMiddleware(responseHeadersTestConfig(t, first, second))(func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusOK)
	})
	ctx := preAuthTestCtx()
	handler(ctx)

	if got := strings.Join(calls, ","); got != "second,first" {
		t.Fatalf("hook order = %q, want second,first", got)
	}
	if got := string(ctx.Response.Header.Peek("X-Order")); got != "first" {
		t.Fatalf("X-Order = %q, want first", got)
	}
}

// responseHeaderValues returns every value of a live response header, including Set-Cookie.
func responseHeaderValues(ctx *fasthttp.RequestCtx, name string) []string {
	var values []string
	for key, value := range ctx.Response.Header.All() {
		if strings.EqualFold(string(key), name) {
			values = append(values, string(value))
		}
	}
	return values
}

func TestTransportResponseHeadersHook_RepeatedHeaders(t *testing.T) {
	tests := []struct {
		name       string
		hook       func(resp *schemas.HTTPResponseMetadata)
		wantLink   []string
		wantCookie []string
		wantExtra  string
	}{
		{
			name:       "no-op hook preserves repeated headers",
			hook:       func(*schemas.HTTPResponseMetadata) {},
			wantLink:   []string{"<a>; rel=preload", "<b>; rel=preload"},
			wantCookie: []string{"a=1", "b=2"},
		},
		{
			name:       "unrelated header change leaves repeated headers untouched",
			hook:       func(resp *schemas.HTTPResponseMetadata) { resp.SetHeader("X-Extra", "1") },
			wantLink:   []string{"<a>; rel=preload", "<b>; rel=preload"},
			wantCookie: []string{"a=1", "b=2"},
			wantExtra:  "1",
		},
		{
			name:       "deleting a repeated header removes every value",
			hook:       func(resp *schemas.HTTPResponseMetadata) { resp.DeleteHeader("Link") },
			wantLink:   nil,
			wantCookie: []string{"a=1", "b=2"},
		},
		{
			name:       "changing a repeated header replaces every value",
			hook:       func(resp *schemas.HTTPResponseMetadata) { resp.SetHeader("Link", "<c>; rel=preload") },
			wantLink:   []string{"<c>; rel=preload"},
			wantCookie: []string{"a=1", "b=2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := &fakeResponseHeadersPlugin{
				name: "repeated-headers",
				hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
					tt.hook(resp)
					return nil
				},
			}
			// Streaming path: the buffered path also runs the post-hook write-back, which is covered separately.
			handler := TransportInterceptorMiddleware(responseHeadersTestConfig(t, plugin))(func(ctx *fasthttp.RequestCtx) {
				ctx.SetContentType("text/event-stream")
				ctx.SetUserValue(schemas.BifrostContextKeyDeferTraceCompletion, true)
				ctx.Response.SetBodyStream(bytes.NewReader([]byte("data: ok\n\n")), -1)
				ctx.Response.Header.Add("Link", "<a>; rel=preload")
				ctx.Response.Header.Add("Link", "<b>; rel=preload")
				ctx.Response.Header.Add("Set-Cookie", "a=1")
				ctx.Response.Header.Add("Set-Cookie", "b=2")
			})
			ctx := preAuthTestCtx()
			handler(ctx)
			defer ctx.Response.CloseBodyStream()

			if got := responseHeaderValues(ctx, "Link"); !reflect.DeepEqual(got, tt.wantLink) {
				t.Fatalf("Link = %q, want %q", got, tt.wantLink)
			}
			if got := responseHeaderValues(ctx, "Set-Cookie"); !reflect.DeepEqual(got, tt.wantCookie) {
				t.Fatalf("Set-Cookie = %q, want %q", got, tt.wantCookie)
			}
			if got := string(ctx.Response.Header.Peek("X-Extra")); got != tt.wantExtra {
				t.Fatalf("X-Extra = %q, want %q", got, tt.wantExtra)
			}
		})
	}
}

// TestTransportResponseHeadersHook_PreAuthShortCircuits asserts plugin-produced responses from the
// pre-auth phase still run the response-headers hook, like the post-auth short-circuits do.
func TestTransportResponseHeadersHook_PreAuthShortCircuits(t *testing.T) {
	SetLogger(&mockLogger{})
	tests := []struct {
		name       string
		hook       func(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error)
		wantStatus int
	}{
		{
			name: "hook error",
			hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
				return nil, context.DeadlineExceeded
			},
			wantStatus: fasthttp.StatusInternalServerError,
		},
		{
			name: "short-circuit response",
			hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
				return &schemas.HTTPResponse{StatusCode: fasthttp.StatusForbidden, Headers: map[string]string{}, Body: []byte("denied")}, nil
			},
			wantStatus: fasthttp.StatusForbidden,
		},
		{
			name: "rejected path rewrite",
			hook: func(_ *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
				req.Path = "/v1/embeddings"
				return nil, nil
			},
			wantStatus: fasthttp.StatusConflict,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := &fakeResponseHeadersPlugin{
				name: "response-headers",
				hook: func(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
					resp.SetHeader("X-Request-Trace", "abc123")
					return nil
				},
			}
			config := preAuthTestConfig(&fakePreAuthPlugin{name: "pre-auth", hook: tt.hook}, headers)
			handler := TransportPreAuthInterceptorMiddleware(config)(func(_ *fasthttp.RequestCtx) {
				t.Fatal("expected the chain to stop in the pre-auth phase")
			})
			ctx := preAuthTestCtx()
			handler(ctx)

			if got := ctx.Response.StatusCode(); got != tt.wantStatus {
				t.Fatalf("status = %d, want %d", got, tt.wantStatus)
			}
			if got := string(ctx.Response.Header.Peek("X-Request-Trace")); got != "abc123" {
				t.Fatalf("X-Request-Trace = %q, want abc123", got)
			}
		})
	}
}

// TestSecurityHeadersMiddleware_APINoStore verifies that /api/ responses carry
// Cache-Control: no-store unless the handler sets its own policy, so a CDN never serves
// one user's session or config data to another. Non-API paths are left alone.
func TestSecurityHeadersMiddleware_APINoStore(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		handlerSets string
		want        string
	}{
		{name: "api path gets no-store", path: "/api/session/is-auth-enabled", want: "no-store"},
		{name: "api path keeps handler policy", path: "/api/branding/logo", handlerSets: "private, max-age=86400", want: "private, max-age=86400"},
		{name: "non-api path untouched", path: "/ui/assets/app.js", want: ""},
		{name: "non-api path keeps handler policy", path: "/ui/assets/app.js", handlerSets: "public, max-age=3600", want: "public, max-age=3600"},
		{name: "prefix must match a segment", path: "/apiary", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := SecurityHeadersMiddleware()(func(ctx *fasthttp.RequestCtx) {
				if tt.handlerSets != "" {
					ctx.Response.Header.Set("Cache-Control", tt.handlerSets)
				}
				ctx.SetStatusCode(fasthttp.StatusOK)
			})
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(tt.path)
			handler(ctx)
			if got := string(ctx.Response.Header.Peek("Cache-Control")); got != tt.want {
				t.Fatalf("Cache-Control for %s = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

// TestAuthBypassedMiddleware_MarksRequest pins the marker the server installs when there is
// no config store and so no auth middleware. Handlers that require genuine auth for dangerous
// changes key off BifrostContextKeyAuthBypassed; an unmarked request reads as authenticated,
// so without the marker every such guard fails open in exactly the no-auth deployment.
func TestAuthBypassedMiddleware_MarksRequest(t *testing.T) {
	var sawBypassed, sawLocalAdmin bool
	handler := lib.ChainMiddlewares(func(ctx *fasthttp.RequestCtx) {
		sawBypassed, _ = ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool)
		sawLocalAdmin, _ = ctx.UserValue(schemas.IsLocalAdminContextKey).(bool)
	}, AuthBypassedMiddleware([]string{"*"}, nil))

	handler(&fasthttp.RequestCtx{})

	if !sawBypassed {
		t.Fatalf("expected request to be marked as auth-bypassed")
	}
	// Same posture as the auth-disabled branch of the real middleware: the request
	// is the local admin for ordinary handlers (notifications check this marker
	// directly), while the bypass marker keeps the sensitive-change guards closed.
	if !sawLocalAdmin {
		t.Fatalf("expected request to be marked local admin as well")
	}
}

// Copies the root span's attributes out of a flushed trace, synchronously because
// the tracer pools the trace.
type captureRootAttrsPlugin struct {
	done  chan struct{}
	name  string
	attrs map[string]any
}

func (p *captureRootAttrsPlugin) GetName() string { return "capture-root-attrs" }
func (p *captureRootAttrsPlugin) Cleanup() error  { return nil }
func (p *captureRootAttrsPlugin) Inject(_ context.Context, trace *schemas.Trace) error {
	defer close(p.done)
	if trace == nil || trace.RootSpan == nil {
		return nil
	}
	p.name = trace.RootSpan.Name
	p.attrs = make(map[string]any, len(trace.RootSpan.Attributes))
	for k, v := range trace.RootSpan.Attributes {
		p.attrs[k] = v
	}
	return nil
}

// The root span must carry the stable OTel HTTP attributes, with http.route as the
// matched route template rather than the raw path (#7438).
func TestTracingMiddleware_RootSpanCarriesStableHTTPSemconv(t *testing.T) {
	SetLogger(&mockLogger{})

	store := tracing.NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := tracing.NewTracer(store, nil, nil)
	defer tracer.Stop()

	plugin := &captureRootAttrsPlugin{done: make(chan struct{})}
	tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/openai/v1/chat/completions?stream=true")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("User-Agent", "bifrost-test/1.0")

	NewTracingMiddleware(tracer).Middleware()(func(c *fasthttp.RequestCtx) {
		// The router resolves the route template only once it dispatches, so this lands
		// after the span opens, mirroring the real chain.
		c.SetUserValue(string(schemas.BifrostContextKeyHTTPRoute), "/openai/v1/chat/completions")
		c.Response.SetStatusCode(fasthttp.StatusOK)
	})(ctx)

	select {
	case <-plugin.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trace injection")
	}

	want := map[string]any{
		"http.route":                "/openai/v1/chat/completions",
		"http.request.method":       "POST",
		"http.response.status_code": 200,
		"url.path":                  "/openai/v1/chat/completions",
		"url.scheme":                "http",
		"user_agent.original":       "bifrost-test/1.0",
	}
	for k, v := range want {
		if got := plugin.attrs[k]; got != v {
			t.Errorf("stable attribute %s = %#v, want %#v", k, got, v)
		}
	}

	// Deprecated keys stay so existing dashboards keep working.
	legacy := map[string]any{
		"http.method":      "POST",
		"http.url":         "/openai/v1/chat/completions",
		"http.user_agent":  "bifrost-test/1.0",
		"http.status_code": 200,
	}
	for k, v := range legacy {
		if got := plugin.attrs[k]; got != v {
			t.Errorf("legacy attribute %s = %#v, want %#v (must stay)", k, got, v)
		}
	}
}

// The query string is dropped rather than redacted, and an unknown HTTP method
// collapses to _OTHER so it cannot inflate cardinality.
func TestTracingMiddleware_RootSpanDropsQueryAndNormalizes(t *testing.T) {
	SetLogger(&mockLogger{})

	run := func(t *testing.T, uri, method string) (string, map[string]any) {
		t.Helper()
		store := tracing.NewTraceStore(5*time.Minute, nil)
		defer store.Stop()
		tracer := tracing.NewTracer(store, nil, nil)
		defer tracer.Stop()
		plugin := &captureRootAttrsPlugin{done: make(chan struct{})}
		tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)

		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(uri)
		ctx.Request.Header.SetMethod(method)
		NewTracingMiddleware(tracer).Middleware()(func(*fasthttp.RequestCtx) {})(ctx)

		select {
		case <-plugin.done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for trace injection")
		}
		return plugin.name, plugin.attrs
	}

	// Dropping rather than redacting means no denylist can go stale. The query must
	// reach neither an attribute nor the span name.
	t.Run("the query string reaches nothing on the span", func(t *testing.T) {
		name, attrs := run(t, "/v1/realtime?ticket=SUPERSECRET&%74oken=ALSOSECRET&model=gpt-4o", "GET")

		if _, ok := attrs["url.query"]; ok {
			t.Error("url.query must not be set at all")
		}
		if got := attrs["url.path"]; got != "/v1/realtime" {
			t.Errorf("url.path = %#v, want %q", got, "/v1/realtime")
		}
		if got := attrs["http.url"]; got != "/v1/realtime" {
			t.Errorf("http.url = %#v, want the path with no query", got)
		}
		if name != "/v1/realtime" {
			t.Errorf("span name = %q, want the path with no query", name)
		}
		for k, v := range attrs {
			if str, ok := v.(string); ok && (strings.Contains(str, "SECRET") || strings.Contains(str, "gpt-4o")) {
				t.Errorf("attribute %s carried query content: %q", k, str)
			}
		}
	})

	t.Run("unknown method collapses to _OTHER", func(t *testing.T) {
		_, attrs := run(t, "/v1/chat/completions", "FOOBAR")
		if got := attrs["http.request.method"]; got != "_OTHER" {
			t.Errorf("http.request.method = %#v, want %q", got, "_OTHER")
		}
		if got := attrs["http.request.method_original"]; got != "FOOBAR" {
			t.Errorf("http.request.method_original = %#v, want %q", got, "FOOBAR")
		}
		// The deprecated key keeps the raw value it has always carried.
		if got := attrs["http.method"]; got != "FOOBAR" {
			t.Errorf("http.method = %#v, want %q", got, "FOOBAR")
		}
	})

	t.Run("known method is passed through without an original", func(t *testing.T) {
		_, attrs := run(t, "/v1/chat/completions", "POST")
		if got := attrs["http.request.method"]; got != "POST" {
			t.Errorf("http.request.method = %#v, want %q", got, "POST")
		}
		if _, ok := attrs["http.request.method_original"]; ok {
			t.Error("http.request.method_original must be absent for a known method")
		}
	})
}

// TestAuthMiddleware_ConfiguredSetupToken_OutlivesFirstAdmin pins the second use of the
// operator-configured setup token: proving control when auth_config is changed while
// dashboard auth is disabled. Unlike the first-admin bootstrap gate it must keep matching
// only the exact configured value after an admin account exists and after
// ClearBootstrapToken, and it must never match when no token is configured.
func TestAuthMiddleware_ConfiguredSetupToken_OutlivesFirstAdmin(t *testing.T) {
	SetLogger(&mockLogger{})
	const token = "test-setup-token"
	am, err := InitAuthMiddleware(newRealOAuth2Store(t), &configstore.ClientConfig{}, nil, nil, token)
	if err != nil {
		t.Fatalf("InitAuthMiddleware: %v", err)
	}

	if !am.CheckConfiguredSetupToken(token) {
		t.Error("the configured token must match before any admin exists")
	}
	if am.CheckConfiguredSetupToken("wrong") || am.CheckConfiguredSetupToken("") {
		t.Error("a wrong or empty token must not match")
	}

	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("password"),
		IsEnabled:     true,
	})
	am.ClearBootstrapToken()

	if !am.CheckBootstrapToken("anything") {
		t.Error("the first-admin gate must still open once an admin account exists")
	}
	if !am.CheckConfiguredSetupToken(token) {
		t.Error("the configured token must keep matching after the first admin is created")
	}
	if am.CheckConfiguredSetupToken("anything") {
		t.Error("an admin account must not make every token match the configured one")
	}

	none, err := InitAuthMiddleware(newRealOAuth2Store(t), &configstore.ClientConfig{}, nil, nil, "")
	if err != nil {
		t.Fatalf("InitAuthMiddleware: %v", err)
	}
	if none.CheckConfiguredSetupToken("") || none.CheckConfiguredSetupToken("anything") {
		t.Error("with no token configured nothing may match")
	}
}

// zstdWindow512MiBFrame is a complete zstd frame (magic, frame header with a
// Window_Descriptor only, one empty raw last block) whose header declares a
// 512 MiB back-reference window: nine bytes on the wire, no decoded output.
var zstdWindow512MiBFrame = []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x98, 0x01, 0x00, 0x00}

func TestRequestDecompressionMiddleware_ZstdDeclaredWindowBeyondLimitRejected(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 100,
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.SetRequestURI("/v1/chat/completions")
	ctx.Request.Header.Set("Content-Encoding", "zstd")
	ctx.Request.SetBodyRaw(zstdWindow512MiBFrame)

	nextCalled := false
	handler := RequestDecompressionMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		nextCalled = true
	})

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	handler(ctx)
	runtime.ReadMemStats(&after)

	if nextCalled {
		t.Fatal("next handler must not run for a frame declaring a window beyond the limit")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusRequestEntityTooLarge {
		t.Fatalf("expected status 413, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 32<<20 {
		t.Fatalf("middleware allocated %d bytes for a 9-byte frame; the declared window must be refused before it is allocated", delta)
	}
	var bifrostErr schemas.BifrostError
	if err := json.Unmarshal(ctx.Response.Body(), &bifrostErr); err != nil {
		t.Fatalf("failed to decode error response: %v", err)
	}
	if bifrostErr.Error == nil || !strings.Contains(bifrostErr.Error.Message, "window size exceeded") {
		t.Fatalf("unexpected error message: %#v", bifrostErr.Error)
	}
}

func TestRequestDecompressionMiddleware_StreamingPath_DecompressedSizeLimit(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 1,
	}})

	// 4 MiB of zeros gzips to a few KiB: a small wire body that expands well past the 1 MB cap.
	plainBody := make([]byte, 4<<20)
	compressedBody, err := gzipCompress(plainBody)
	if err != nil {
		t.Fatalf("failed to gzip test payload: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "gzip")
	ctx.Request.SetBodyStream(bytes.NewReader(compressedBody), -1)

	var readErr error
	var readBytes int64
	handler := RequestDecompressionMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		readBytes, readErr = io.Copy(io.Discard, ctx.RequestBodyStream())
	})
	handler(ctx)

	if !errors.Is(readErr, errRequestBodyTooLarge) {
		t.Fatalf("expected the body stream to fail with errRequestBodyTooLarge, got %v after %d bytes", readErr, readBytes)
	}
	if readBytes > int64(1<<20)+1 {
		t.Fatalf("stream yielded %d decompressed bytes, more than the 1 MB cap", readBytes)
	}
}

func TestRequestDecompressionMiddleware_StreamingPath_ZstdDeclaredWindowBounded(t *testing.T) {
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		MaxRequestBodySizeMB: 100,
	}})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("Content-Encoding", "zstd")
	// Chunked (size -1) takes the streaming path, where the decoder error surfaces
	// lazily when the handler reads the body rather than at middleware time. The
	// point this pins is that the bounded decoder refuses the declared window
	// instead of allocating it.
	ctx.Request.SetBodyStream(bytes.NewReader(zstdWindow512MiBFrame), -1)

	var readErr error
	handler := RequestDecompressionMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		_, readErr = io.Copy(io.Discard, ctx.RequestBodyStream())
	})

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	handler(ctx)
	runtime.ReadMemStats(&after)

	if readErr == nil {
		t.Fatal("expected reading the body to fail on the declared oversized window")
	}
	if !strings.Contains(readErr.Error(), "window size exceeded") {
		t.Fatalf("unexpected read error: %v", readErr)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 32<<20 {
		t.Fatalf("streaming decode allocated %d bytes for a 9-byte frame; the declared window must be refused, not allocated", delta)
	}
}

func TestLimitedBodyReader_ExactLimitPassesOneByteOverFails(t *testing.T) {
	exact := bytes.Repeat([]byte("x"), 16)
	got, err := io.ReadAll(newLimitedBodyReader(bytes.NewReader(exact), 16))
	if err != nil || len(got) != 16 {
		t.Fatalf("exact-limit body: got %d bytes, err %v", len(got), err)
	}

	over := bytes.Repeat([]byte("x"), 17)
	_, err = io.ReadAll(newLimitedBodyReader(bytes.NewReader(over), 16))
	if !errors.Is(err, errRequestBodyTooLarge) {
		t.Fatalf("one-byte-over body: expected errRequestBodyTooLarge, got %v", err)
	}
}

func TestRecoveryMiddleware_PanicBecomesInternalServerErrorAndServerKeepsServing(t *testing.T) {
	SetLogger(&mockLogger{})
	handler := RecoveryMiddleware(newRecoveryTestCors(t))(func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) == "/panic" {
			var pc *[]byte
			_ = (*pc)[:1] // nil dereference: the kind of runtime panic a parser raises
		}
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBodyString("ok")
	})

	server := &fasthttp.Server{Handler: handler}
	ln := fasthttputil.NewInmemoryListener()
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()

	client := &fasthttp.Client{
		Dial: func(addr string) (net.Conn, error) {
			return ln.Dial()
		},
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}

	status, body, err := client.Get(nil, "http://bifrost/panic")
	if err != nil {
		t.Fatalf("panicking request should still get a response, got transport error: %v", err)
	}
	if status != fasthttp.StatusInternalServerError {
		t.Fatalf("expected 500 for the panicking request, got %d: %s", status, body)
	}
	var bifrostErr schemas.BifrostError
	if err := json.Unmarshal(body, &bifrostErr); err != nil {
		t.Fatalf("failed to decode error response: %v", err)
	}
	if bifrostErr.Error == nil || bifrostErr.Error.Message != "internal server error" {
		t.Fatalf("unexpected error payload: %s", body)
	}

	status, body, err = client.Get(nil, "http://bifrost/ok")
	if err != nil {
		t.Fatalf("server must keep serving after a recovered panic, got %v", err)
	}
	if status != fasthttp.StatusOK || string(body) != "ok" {
		t.Fatalf("follow-up request got %d %q, want 200 ok", status, body)
	}
}

// A disconnected caller leaves its worker still writing, so flushing at handler return
// would send every connector a trace with no cost or model.
func TestTracingMiddleware_DeferredCompletionWaitsForWorker(t *testing.T) {
	SetLogger(&mockLogger{})

	store := tracing.NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := tracing.NewTracer(store, nil, nil)
	defer tracer.Stop()

	plugin := &captureRootAttrsPlugin{done: make(chan struct{})}
	tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)

	var traceID string
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/chat/completions")
	ctx.Request.Header.SetMethod("POST")

	NewTracingMiddleware(tracer).Middleware()(func(c *fasthttp.RequestCtx) {
		traceID, _ = c.UserValue(schemas.BifrostContextKeyTraceID).(string)
		// The caller's context ended and the worker won the handoff.
		tracer.DeferTraceCompletion(traceID)
		c.Response.SetStatusCode(499)
	})(ctx)

	// Handler returned and the defer ran; nothing may be exported yet.
	select {
	case <-plugin.done:
		t.Fatal("trace was flushed at handler return despite a worker still owning it")
	case <-time.After(150 * time.Millisecond):
	}

	// The worker now finishes: it writes the late attributes, then completes the trace.
	if h := tracer.GetSpanHandleByID(traceID, nil); h != nil {
		tracer.SetAttribute(h, "gen_ai.usage.cost", 0.0421)
	}
	tracer.ClearTraceCompletionDeferral(traceID)
	tracer.CompleteAndFlushTrace(traceID)

	select {
	case <-plugin.done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker completion did not flush the trace")
	}

	// Exported exactly once, and carrying the worker's late write.
	if got := plugin.attrs["gen_ai.usage.cost"]; got != 0.0421 {
		t.Errorf("exported cost = %#v, want 0.0421 (the worker's late write must be in the snapshot)", got)
	}
	if tracer.IsTraceCompletionDeferred(traceID) {
		t.Error("deferral marker outlived completion")
	}
}

// Only the transport defer sees the transport plugin logs, so without the handoff the
// worker can flush before they are attached.
func TestTracingMiddleware_TransportLogsSurviveWorkerCompletion(t *testing.T) {
	SetLogger(&mockLogger{})

	store := tracing.NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := tracing.NewTracer(store, nil, nil)
	defer tracer.Stop()

	plugin := &capturePluginLogsPlugin{done: make(chan struct{})}
	tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)

	var traceID string
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/chat/completions")
	ctx.Request.Header.SetMethod("POST")

	NewTracingMiddleware(tracer).Middleware()(func(c *fasthttp.RequestCtx) {
		traceID, _ = c.UserValue(schemas.BifrostContextKeyTraceID).(string)
		tracer.DeferTraceCompletion(traceID)
		c.SetUserValue(schemas.BifrostContextKeyTransportPluginLogs, []schemas.PluginLogEntry{
			{PluginName: "transport-probe", Message: "transport-log-marker"},
		})
		c.Response.SetStatusCode(499)
	})(ctx)

	// The worker completes only after the handoff.
	tracer.AwaitTransportHandoff(traceID)
	tracer.ClearTraceCompletionDeferral(traceID)
	tracer.CompleteAndFlushTrace(traceID)

	select {
	case <-plugin.done:
	case <-time.After(2 * time.Second):
		t.Fatal("trace never reached the connector")
	}
	if !plugin.sawTransportLog {
		t.Error("transport plugin logs were dropped; only the transport defer can see them")
	}
}

// Records whether the transport's own log entry survived.
type capturePluginLogsPlugin struct {
	done            chan struct{}
	sawTransportLog bool
}

func (p *capturePluginLogsPlugin) GetName() string { return "capture-plugin-logs" }
func (p *capturePluginLogsPlugin) Cleanup() error  { return nil }
func (p *capturePluginLogsPlugin) Inject(_ context.Context, trace *schemas.Trace) error {
	defer close(p.done)
	for _, entry := range trace.PluginLogs {
		if entry.Message == "transport-log-marker" {
			p.sawTransportLog = true
		}
	}
	return nil
}

// TestIsSameOrigin pins how an Origin is compared with the Host the request was sent to: hosts
// case-insensitively, the scheme's default port made explicit on either side, IPv6 brackets kept,
// userinfo ignored, and anything that is not an http(s) origin never the same.
func TestIsSameOrigin(t *testing.T) {
	cases := []struct {
		origin, host string
		want         bool
	}{
		{"http://bifrost.internal:8080", "bifrost.internal:8080", true},
		{"http://Bifrost.Internal:8080", "bifrost.internal:8080", true},
		{"HTTP://bifrost.internal:8080", "bifrost.internal:8080", true},
		{"https://b.example", "b.example:443", true},
		{"https://b.example:443", "b.example", true},
		{"http://b.example", "b.example:80", true},
		{"http://b.example", "b.example", true},
		{"http://[::1]:8080", "[::1]:8080", true},
		{"http://[::1]", "[::1]:80", true},
		{"http://user@b.example:8080", "b.example:8080", true},
		{"http://b.example:8080/", "b.example:8080", true},
		{"http://b.example:8080", "b.example:8081", false},
		{"https://b.example", "b.example:80", false},
		{"http://b.example", "b.example:443", false},
		{"http://evil.example", "b.example", false},
		{"ftp://b.example", "b.example", false},
		{"null", "b.example", false},
		{"", "b.example", false},
		{"http://b.example", "", false},
		{"http://", "b.example", false},
		{"http://b.example:port", "b.example:port", false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, isSameOrigin(tc.origin, tc.host), "isSameOrigin(%q, %q)", tc.origin, tc.host)
	}
}

// BenchmarkAuthBypassedMiddlewareOriginCheck measures the auth-bypassed management middleware on
// an /api request with no Origin (CLI and SDKs), a same-origin dashboard request served from a
// non-localhost address (localhost origins are accepted before the host comparison runs), and a
// request from an origin listed in allowed_origins.
func BenchmarkAuthBypassedMiddlewareOriginCheck(b *testing.B) {
	handler := AuthBypassedMiddleware([]string{"https://app.example.com"}, nil)(func(*fasthttp.RequestCtx) {})
	cases := []struct{ name, host, origin string }{
		{"no_origin", "bifrost.internal:8080", ""},
		{"same_origin", "bifrost.internal:8080", "http://bifrost.internal:8080"},
		{"allowed_origin", "bifrost.internal:8080", "https://app.example.com"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			// fasthttp reuses one RequestCtx per connection; so does the benchmark.
			ctx := &fasthttp.RequestCtx{}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ctx.Request.Reset()
				ctx.ResetUserValues()
				ctx.Request.SetRequestURI("/api/providers")
				ctx.Request.Header.SetHost(tc.host)
				if tc.origin != "" {
					ctx.Request.Header.Set("Origin", tc.origin)
				}
				handler(ctx)
				if ctx.Response.StatusCode() == fasthttp.StatusForbidden {
					b.Fatalf("%s was refused: %s", tc.name, ctx.Response.Body())
				}
			}
		})
	}
}

// BenchmarkRequestDecompressionMiddleware measures the decompression middleware on a 4 KiB JSON
// request body sent uncompressed (the common case, which it passes straight through) and gzipped
// (decompressed under the expansion bound and the in-flight budget), plus a 10 MiB SDK-like body
// (about 1.5 MiB gzipped) and 1 MiB of zeros (about 1 KiB gzipped, the high-ratio extreme).
func BenchmarkRequestDecompressionMiddleware(b *testing.B) {
	config := libtest.WithSettings(b, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{MaxRequestBodySizeMB: 100}})
	handler := RequestDecompressionMiddleware(config)(func(*fasthttp.RequestCtx) {})
	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"` + strings.Repeat("hello world ", 340) + `"}]}`)
	compressed, err := gzipCompress(body)
	if err != nil {
		b.Fatal(err)
	}
	sdkCompressed, err := gzipCompress(sdkLikeJSONBody(b, 10*1024*1024))
	if err != nil {
		b.Fatal(err)
	}
	zeros, err := gzipCompress(make([]byte, 1024*1024))
	if err != nil {
		b.Fatal(err)
	}
	cases := []struct {
		name, encoding string
		payload        []byte
	}{
		{"uncompressed", "", body},
		{"gzip", "gzip", compressed},
		{"gzip-sdk-10MiB", "gzip", sdkCompressed},
		{"gzip-zeros-1MiB", "gzip", zeros},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			// fasthttp reuses one RequestCtx per connection; so does the benchmark.
			ctx := &fasthttp.RequestCtx{}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ctx.Request.Reset()
				ctx.Request.Header.SetMethod(fasthttp.MethodPost)
				ctx.Request.SetRequestURI("/v1/chat/completions")
				ctx.Request.Header.SetContentType("application/json")
				if tc.encoding != "" {
					ctx.Request.Header.Set("Content-Encoding", tc.encoding)
				}
				ctx.Request.SetBody(tc.payload)
				handler(ctx)
			}
		})
	}
}

// BenchmarkRequestDecompressionMiddlewareParallel sends a 10 MiB SDK-like body, about 1.5 MiB
// gzipped, through one middleware instance from many goroutines at once, with the handler held
// for 5ms to stand in for the upstream call the in-flight budget is held across. 503/op is the
// share of requests refused for budget; the body inflates to a tenth of the 100 MiB cap, so a
// budget of four times the cap should refuse none of them below about 40 concurrent.
func BenchmarkRequestDecompressionMiddlewareParallel(b *testing.B) {
	config := libtest.WithSettings(b, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{MaxRequestBodySizeMB: 100}})
	compressed, err := gzipCompress(sdkLikeJSONBody(b, 10*1024*1024))
	if err != nil {
		b.Fatal(err)
	}
	for _, perProc := range []int{1, 2, 4} {
		goroutines := perProc * runtime.GOMAXPROCS(0)
		b.Run(fmt.Sprintf("concurrent-%d", goroutines), func(b *testing.B) {
			handler := RequestDecompressionMiddleware(config)(func(*fasthttp.RequestCtx) {
				time.Sleep(5 * time.Millisecond)
			})
			var total, refused atomic.Int64
			b.SetParallelism(perProc)
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				ctx := &fasthttp.RequestCtx{}
				for pb.Next() {
					ctx.Request.Reset()
					ctx.Response.Reset()
					ctx.Request.Header.SetMethod(fasthttp.MethodPost)
					ctx.Request.SetRequestURI("/v1/chat/completions")
					ctx.Request.Header.SetContentType("application/json")
					ctx.Request.Header.Set("Content-Encoding", "gzip")
					ctx.Request.SetBody(compressed)
					handler(ctx)
					total.Add(1)
					if ctx.Response.StatusCode() == fasthttp.StatusServiceUnavailable {
						refused.Add(1)
					}
				}
			})
			b.ReportMetric(float64(refused.Load())/float64(total.Load()), "503/op")
		})
	}
}

// A connector rebuilding the caller's parent context needs the vendor trace state, which
// rides tracestate rather than traceparent. It is captured as a trace attribute, not from
// RequestHeaders, which exist only when a plugin opted into header capture.
func TestTracingMiddleware_CapturesTraceState(t *testing.T) {
	SetLogger(&mockLogger{})

	store := tracing.NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := tracing.NewTracer(store, nil, nil)
	defer tracer.Stop()
	mw := NewTracingMiddleware(tracer).Middleware()

	const traceState = "dd=s:2;t.llmobs_ml_app:checkout-agent"
	// Read inside the handler: the middleware completes the trace on the way out and the
	// pooled object is reset, so a pointer held past the call sees nil attributes.
	run := func(headers map[string]string) string {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/openai/v1/chat/completions")
		ctx.Request.Header.SetMethod("POST")
		for k, v := range headers {
			ctx.Request.Header.Set(k, v)
		}
		var got string
		mw(func(c *fasthttp.RequestCtx) {
			id, _ := c.UserValue(schemas.BifrostContextKeyTraceID).(string)
			if trace := store.GetTrace(id); trace != nil {
				v, _ := trace.GetAttribute(schemas.TraceAttrTraceState)
				got, _ = v.(string)
			}
		})(ctx)
		return got
	}

	if got := run(map[string]string{
		"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"tracestate":  traceState,
	}); got != traceState {
		t.Errorf("tracestate attribute = %q, want %q", got, traceState)
	}

	// No traceparent means no parent to rebuild, so a lone tracestate is not stored.
	if got := run(map[string]string{"tracestate": traceState}); got != "" {
		t.Errorf("tracestate stored with no traceparent: %q", got)
	}
}

// TestLogRequestTargetRedactsAPIKeyQuery pins that a key sent in the query string never reaches the access log,
// including under a percent-encoded name.
func TestLogRequestTargetRedactsAPIKeyQuery(t *testing.T) {
	for uri, want := range map[string]string{
		"/voice-live/realtime?api-version=2026-07-15&model=gpt-realtime-vl&api-key=sk-bf-secret": "/voice-live/realtime?api-version=2026-07-15&model=gpt-realtime-vl&api-key=REDACTED",
		"/v1/chat/completions?stream=true":                                  "/v1/chat/completions?stream=true",
		"/voice-live/realtime?%61pi-key=sk-bf-secret&model=gpt-realtime-vl": "/voice-live/realtime?api-key=REDACTED&model=gpt-realtime-vl",
		"/azure/voice-live/realtime?api%2Dkey=sk-bf-secret":                 "/azure/voice-live/realtime?api-key=REDACTED",
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(uri)
		if got := logRequestTarget(ctx); got != want {
			t.Errorf("logRequestTarget(%q) = %q, want %q", uri, got, want)
		}
	}
}

// TestVirtualKeyFromHeadersXiAPIKey pins that an ElevenLabs client's xi-api-key is a virtual key only with the sk-bf- prefix.
func TestVirtualKeyFromHeadersXiAPIKey(t *testing.T) {
	for value, want := range map[string]string{"sk-bf-elevenlabs-vk": "sk-bf-elevenlabs-vk", "real-elevenlabs-key": ""} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.Set("xi-api-key", value)
		if got := virtualKeyFromHeaders(ctx); got != want {
			t.Errorf("virtualKeyFromHeaders(xi-api-key %q) = %q, want %q", value, got, want)
		}
		if got := hasVirtualKeyCredential(ctx); got != (want != "") {
			t.Errorf("hasVirtualKeyCredential(xi-api-key %q) = %v, want %v", value, got, want != "")
		}
	}
}

// TestLogRequestTargetRedactsLiveKeyQuery pins that the key a Gemini Live client sends as ?key= never reaches
// the access log, that every repeat of a secret name is redacted, and that a name that only resembles one is left alone.
func TestLogRequestTargetRedactsLiveKeyQuery(t *testing.T) {
	for uri, want := range map[string]string{
		"/genai/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent?key=sk-bf-secret": "/genai/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent?key=REDACTED",
		"/genai/ws/live?ke%79=sk-bf-secret&alt=json":                                                           "/genai/ws/live?key=REDACTED&alt=json",
		"/genai/ws/live?key=AIza-secret&api-key=sk-bf-secret":                                                  "/genai/ws/live?key=REDACTED&api-key=REDACTED",
		"/genai/ws/live?key=a&key=b":                                                                           "/genai/ws/live?key=REDACTED&key=REDACTED",
		"/voice-live/realtime?api-key=a&model=m&api-key=b":                                                     "/voice-live/realtime?api-key=REDACTED&model=m&api-key=REDACTED",
		"/api/logs?keys=a&key_name=b":                                                                          "/api/logs?keys=a&key_name=b",
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(uri)
		if got := logRequestTarget(ctx); got != want {
			t.Errorf("logRequestTarget(%q) = %q, want %q", uri, got, want)
		}
	}
}

// TestLogRequestTargetRedactsACredentialAHookDeleted pins that the access log redacts the target
// the client sent, even after a pre hook deleted the credential from the parsed query.
func TestLogRequestTargetRedactsACredentialAHookDeleted(t *testing.T) {
	for _, name := range []string{"key", "api-key"} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/genai/ws/live?" + name + "=sk-bf-secret&alt=json")
		ctx.QueryArgs().Del(name)
		got := logRequestTarget(ctx)
		if strings.Contains(got, "sk-bf-secret") {
			t.Errorf("logRequestTarget after deleting %s = %q, which carries the credential", name, got)
		}
		if want := "/genai/ws/live?" + name + "=REDACTED&alt=json"; got != want {
			t.Errorf("logRequestTarget after deleting %s = %q, want %q", name, got, want)
		}
	}
}

// BenchmarkLogRequestTarget measures the access log target on a request without a query string, the common case.
func BenchmarkLogRequestTarget(b *testing.B) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/chat/completions")
	b.ReportAllocs()
	for b.Loop() {
		_ = logRequestTarget(ctx)
	}
}

// BenchmarkLogRequestTargetQuery measures the access log target on a request whose query string holds no secret.
func BenchmarkLogRequestTargetQuery(b *testing.B) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/logs?limit=50&offset=100&providers=openai")
	b.ReportAllocs()
	for b.Loop() {
		_ = logRequestTarget(ctx)
	}
}

// BenchmarkLogRequestTargetRedacted measures the access log target on a request that carries a secret.
func BenchmarkLogRequestTargetRedacted(b *testing.B) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/genai/ws/live?alt=json&key=sk-bf-secret")
	b.ReportAllocs()
	for b.Loop() {
		_ = logRequestTarget(ctx)
	}
}

// manyMCPParamHeaders is an Access-Control-Request-Headers value naming n mcp-param- headers.
func manyMCPParamHeaders(n int) string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("mcp-param-p%d", i)
	}
	return strings.Join(names, ", ")
}

// Echoing a preflight's mcp-param- names costs one allocation however many it lists, and a
// disallowed origin gets no CORS headers.
func TestCorsMiddleware_MCPParamHeadersAreBounded(t *testing.T) {
	requested := manyMCPParamHeaders(500)
	defaults, requestedBytes := corsAllowHeaders(nil), []byte(requested)
	if got, want := appendMCPParamHeaders(defaults, requestedBytes), defaults+", "+requested; got != want {
		t.Fatalf("every name must be echoed, in order: got %d bytes, want %d", len(got), len(want))
	}
	if allocs := testing.AllocsPerRun(20, func() { _ = appendMCPParamHeaders(defaults, requestedBytes) }); allocs > 1 {
		t.Fatalf("the list must be built once, not copied per name: %.0f allocs", allocs)
	}
	noParams := []byte("content-type, mcp-method")
	if allocs := testing.AllocsPerRun(20, func() { _ = appendMCPParamHeaders(defaults, noParams) }); allocs != 0 {
		t.Fatalf("a preflight asking for no mcp-param- names must not allocate: %.0f allocs", allocs)
	}

	SetLogger(&mockLogger{})
	handler := NewCorsMiddleware(libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{AllowedOrigins: []string{"https://app.example.com"}}})).Middleware()(func(ctx *fasthttp.RequestCtx) {})
	var ctx fasthttp.RequestCtx
	ctx.Request.Header.SetMethod(fasthttp.MethodOptions)
	ctx.Request.Header.Set("Origin", "https://evil.example.com")
	ctx.Request.Header.Set("Access-Control-Request-Headers", requested)
	handler(&ctx)
	if got := ctx.Response.Header.Peek("Access-Control-Allow-Headers"); len(got) != 0 {
		t.Fatalf("a disallowed origin must get no CORS headers, got %q", got)
	}
}

// BenchmarkCorsMiddleware measures the CORS headers on a cross-origin request, which every route
// pays, and on an MCP client's preflight.
func BenchmarkCorsMiddleware(b *testing.B) {
	SetLogger(&mockLogger{})
	handler := NewCorsMiddleware(libtest.WithSettings(b, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{AllowedOrigins: []string{"*"}}})).Middleware()(func(ctx *fasthttp.RequestCtx) {})
	cases := []struct {
		name    string
		method  string
		request string
	}{
		{"request", fasthttp.MethodPost, ""},
		{"preflight-mcp", fasthttp.MethodOptions, "content-type, mcp-protocol-version, mcp-method, mcp-name, mcp-param-region"},
		{"preflight-many-params", fasthttp.MethodOptions, manyMCPParamHeaders(500)},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(tc.method)
			ctx.Request.Header.Set("Origin", "https://app.example.com")
			if tc.request != "" {
				ctx.Request.Header.Set("Access-Control-Request-Headers", tc.request)
			}
			b.ReportAllocs()
			for b.Loop() {
				ctx.Response.Reset()
				handler(&ctx)
			}
		})
	}
}

// basePathTestConfig returns a minimal Config with server.base_path set.
func basePathTestConfig(t testing.TB, basePath string) *lib.Config {
	return libtest.WithSettings(t, &lib.Config{ServerConfig: &lib.ServerConfig{BasePath: basePath}}, libtest.Settings{Client: &configstore.ClientConfig{}})
}

// TestBasePathMiddleware_StripsPrefix pins the URI rewrite: the prefix is removed
// on whole-segment matches only, the query survives, and Path() and
// PathOriginal() both see the stripped path.
func TestBasePathMiddleware_StripsPrefix(t *testing.T) {
	cases := []struct {
		uri, wantPath, wantQuery string
	}{
		{"/bifrost", "/", ""},
		{"/bifrost/", "/", ""},
		{"/bifrost/workspace/logs", "/workspace/logs", ""},
		{"/bifrost/api/logs?limit=10&offset=0", "/api/logs", "limit=10&offset=0"},
		{"/bifrost/v1/chat/completions", "/v1/chat/completions", ""},
		{"/bifrost/assets/index-abc.js", "/assets/index-abc.js", ""},
		// Unprefixed requests (a stripping proxy, a /health probe) pass through.
		{"/health", "/health", ""},
		{"/api/logs?limit=1", "/api/logs", "limit=1"},
		{"/", "/", ""},
		// Lookalike prefixes are not segment matches.
		{"/bifrostx/api/logs", "/bifrostx/api/logs", ""},
		{"/bifrost-ui", "/bifrost-ui", ""},
	}
	for _, tc := range cases {
		var gotPath, gotOriginal, gotQuery string
		handler := basePathMiddleware("/bifrost")(func(ctx *fasthttp.RequestCtx) {
			gotPath = string(ctx.Path())
			gotOriginal = string(ctx.Request.URI().PathOriginal())
			gotQuery = string(ctx.QueryArgs().QueryString())
		})
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(tc.uri)
		ctx.Request.Header.SetHost("abc.com")
		handler(ctx)
		assert.Equal(t, tc.wantPath, gotPath, tc.uri)
		assert.Equal(t, tc.wantPath, gotOriginal, tc.uri)
		assert.Equal(t, tc.wantQuery, gotQuery, tc.uri)
		assert.Equal(t, "abc.com", string(ctx.Host()), tc.uri)
	}
}

// TestBasePathMiddleware_NestedPrefix covers a multi-segment prefix.
func TestBasePathMiddleware_NestedPrefix(t *testing.T) {
	var gotPath string
	handler := basePathMiddleware("/tools/llm-gw")(func(ctx *fasthttp.RequestCtx) { gotPath = string(ctx.Path()) })
	for uri, want := range map[string]string{
		"/tools/llm-gw/api/version": "/api/version",
		"/tools/llm-gw":             "/",
		"/tools/api/version":        "/tools/api/version",
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(uri)
		handler(ctx)
		assert.Equal(t, want, gotPath, uri)
	}
}

// TestServerRootHandler_BasePathRouting runs prefixed and unprefixed requests
// through the production root chain and a real router, and checks the stripped
// path is the one the auth whitelist matches against.
func TestServerRootHandler_BasePathRouting(t *testing.T) {
	SetLogger(&mockLogger{})
	r := router.New()
	var hitPath string
	record := func(ctx *fasthttp.RequestCtx) { hitPath = string(ctx.Request.URI().PathOriginal()) }
	r.GET("/health", record)
	r.GET("/api/session/is-auth-enabled", record)
	r.GET("/{filepath:*}", func(ctx *fasthttp.RequestCtx) { hitPath = "ui:" + string(ctx.Path()) })

	handler := ServerRootHandler(newRecoveryTestCors(t), basePathTestConfig(t, "/bifrost"), r.Handler)
	for uri, want := range map[string]string{
		"/bifrost/api/session/is-auth-enabled": "/api/session/is-auth-enabled",
		"/api/session/is-auth-enabled":         "/api/session/is-auth-enabled",
		"/bifrost/health":                      "/health",
		"/health":                              "/health",
		"/bifrost/workspace/logs":              "ui:/workspace/logs",
		"/bifrost/login":                       "ui:/login",
		// The root chain strips the prefix exactly once.
		"/bifrost/bifrost/workspace": "ui:/bifrost/workspace",
	} {
		hitPath = ""
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(uri)
		ctx.Request.Header.SetMethod("GET")
		handler(ctx)
		assert.Equal(t, want, hitPath, uri)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/bifrost/login")
	basePathMiddleware("/bifrost")(func(ctx *fasthttp.RequestCtx) {
		assert.True(t, isAPIRouteWhitelistedAmong(string(ctx.Request.URI().PathOriginal()), nil), "stripped /login must match the system whitelist")
	})(ctx)

	// API responses under the prefix still get the /api/ no-store header.
	ctx = &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/bifrost/api/session/is-auth-enabled")
	ctx.Request.Header.SetMethod("GET")
	handler(ctx)
	assert.Equal(t, "no-store", string(ctx.Response.Header.Peek("Cache-Control")))
}

// TestBasePathMiddleware_RedirectsKeepPrefix pins that a same-origin redirect
// answering a prefixed request stays under the prefix. The router builds its
// trailing-slash and fixed-path redirects from the stripped path, so without
// this the browser would leave the proxy prefix. Redirects that already carry
// the prefix, point at another origin, or answer an unprefixed request are
// left alone.
func TestBasePathMiddleware_RedirectsKeepPrefix(t *testing.T) {
	SetLogger(&mockLogger{})
	r := router.New()
	r.GET("/api/providers", func(*fasthttp.RequestCtx) {})
	r.POST("/api/providers", func(*fasthttp.RequestCtx) {})
	r.GET("/handler/{target}", func(ctx *fasthttp.RequestCtx) {
		switch ctx.UserValue("target") {
		case "prefixed":
			ctx.Redirect("/bifrost/workspace", fasthttp.StatusFound)
		case "external":
			ctx.Redirect("https://idp.example.org/authorize?x=1", fasthttp.StatusFound)
		case "relative":
			ctx.Response.Header.Set("Location", "/workspace/logs?x=1")
			ctx.SetStatusCode(fasthttp.StatusFound)
		case "protocol-relative":
			ctx.Response.Header.Set("Location", "//evil.example.org/x")
			ctx.SetStatusCode(fasthttp.StatusFound)
		case "backslash":
			ctx.Response.Header.Set("Location", "/\\evil.example.org/x")
			ctx.SetStatusCode(fasthttp.StatusFound)
		case "lookalike":
			ctx.Redirect("/bifrostx/y", fasthttp.StatusFound)
		case "foreign-same-host":
			// A third-party OAuth client's redirect_uri that happens to share this host.
			ctx.Response.Header.Set("Location", "http://gw.example.com/app/cb?code=1")
			ctx.SetStatusCode(fasthttp.StatusFound)
			markLocationExternal(ctx)
		case "foreign-same-host-unmarked":
			ctx.Response.Header.Set("Location", "http://gw.example.com/app/cb?code=1")
			ctx.SetStatusCode(fasthttp.StatusFound)
		}
	})
	handler := ServerRootHandler(newRecoveryTestCors(t), basePathTestConfig(t, "/bifrost"), r.Handler)

	cases := []struct {
		method, uri string
		wantStatus  int
		wantLoc     string
	}{
		// Router-generated trailing-slash redirects.
		{"GET", "/bifrost/api/providers/", fasthttp.StatusMovedPermanently, "http://gw.example.com/bifrost/api/providers"},
		{"POST", "/bifrost/api/providers/?a=b", fasthttp.StatusPermanentRedirect, "http://gw.example.com/bifrost/api/providers?a=b"},
		// Router-generated fixed-path (case) redirect.
		{"GET", "/bifrost/API/Providers", fasthttp.StatusMovedPermanently, "http://gw.example.com/bifrost/api/providers"},
		// Unprefixed requests keep the unprefixed redirect.
		{"GET", "/api/providers/", fasthttp.StatusMovedPermanently, "http://gw.example.com/api/providers"},
		// Handler redirects.
		{"GET", "/bifrost/handler/prefixed", fasthttp.StatusFound, "http://gw.example.com/bifrost/workspace"},
		{"GET", "/bifrost/handler/external", fasthttp.StatusFound, "https://idp.example.org/authorize?x=1"},
		{"GET", "/bifrost/handler/relative", fasthttp.StatusFound, "/bifrost/workspace/logs?x=1"},
		{"GET", "/bifrost/handler/protocol-relative", fasthttp.StatusFound, "//evil.example.org/x"},
		{"GET", "/bifrost/handler/backslash", fasthttp.StatusFound, "/\\evil.example.org/x"},
		{"GET", "/bifrost/handler/lookalike", fasthttp.StatusFound, "http://gw.example.com/bifrost/bifrostx/y"},
		// A redirect the handler marked as leaving Bifrost is not pulled under the prefix.
		{"GET", "/bifrost/handler/foreign-same-host", fasthttp.StatusFound, "http://gw.example.com/app/cb?code=1"},
		// Unmarked same-host Locations are still assumed to be ours.
		{"GET", "/bifrost/handler/foreign-same-host-unmarked", fasthttp.StatusFound, "http://gw.example.com/bifrost/app/cb?code=1"},
	}
	for _, tc := range cases {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(tc.uri)
		ctx.Request.Header.SetMethod(tc.method)
		ctx.Request.Header.SetHost("gw.example.com")
		handler(ctx)
		assert.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), tc.method+" "+tc.uri)
		assert.Equal(t, tc.wantLoc, string(ctx.Response.Header.Peek("Location")), tc.method+" "+tc.uri)
	}
}

// TestServerRootHandler_NoBasePathNotWired pins that without a base path the
// prefix is never stripped, i.e. the middleware is not part of the chain.
func TestServerRootHandler_NoBasePathNotWired(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, config := range []*lib.Config{
		basePathTestConfig(t, ""),
		libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}),
	} {
		var gotPath string
		handler := ServerRootHandler(newRecoveryTestCors(t), config, func(ctx *fasthttp.RequestCtx) { gotPath = string(ctx.Path()) })
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/bifrost/api/logs")
		handler(ctx)
		assert.Equal(t, "/bifrost/api/logs", gotPath)
	}
}

// TestBasePathRootHandler pins the exported root wrapper that builds with their
// own root chain (enterprise) use in place of ServerRootHandler: it strips the
// configured prefix once, and without a base path it returns next unchanged.
func TestBasePathRootHandler(t *testing.T) {
	var gotPath string
	next := func(ctx *fasthttp.RequestCtx) { gotPath = string(ctx.Request.URI().PathOriginal()) }

	handler := BasePathRootHandler(basePathTestConfig(t, "/bifrost"), next)
	for uri, want := range map[string]string{
		"/bifrost/api/logs":         "/api/logs",
		"/api/logs":                 "/api/logs",
		"/bifrost":                  "/",
		"/bifrostx/api/logs":        "/bifrostx/api/logs",
		"/bifrost/bifrost/api/logs": "/bifrost/api/logs",
	} {
		gotPath = ""
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(uri)
		handler(ctx)
		assert.Equal(t, want, gotPath, uri)
	}

	for _, config := range []*lib.Config{nil, {}, basePathTestConfig(t, "")} {
		handler := BasePathRootHandler(config, next)
		assert.Equal(t, reflect.ValueOf(next).Pointer(), reflect.ValueOf(handler).Pointer(), "no base path: next is returned as is")
	}
}

// BenchmarkBasePathMiddleware measures the per-request cost of the prefix strip
// when a base path is configured (it is not in the chain otherwise).
func BenchmarkBasePathMiddleware(b *testing.B) {
	noop := func(*fasthttp.RequestCtx) {}
	handler := basePathMiddleware("/bifrost")(noop)
	for name, uri := range map[string]string{
		"prefixed":   "/bifrost/v1/chat/completions?stream=true",
		"unprefixed": "/v1/chat/completions?stream=true",
	} {
		b.Run(name, func(b *testing.B) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetHost("abc.com")
			b.ReportAllocs()
			for b.Loop() {
				ctx.Request.SetRequestURI(uri)
				handler(ctx)
			}
		})
	}
	b.Run("baseline", func(b *testing.B) {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetHost("abc.com")
		b.ReportAllocs()
		for b.Loop() {
			ctx.Request.SetRequestURI("/v1/chat/completions?stream=true")
			_ = ctx.Request.URI()
			noop(ctx)
		}
	})
}

// encodedTraversalPath is routed by fasthttp/router as one opaque segment of
// /api/providers/{provider}, but ctx.Path() decodes it to the whitelisted
// /api/skills/serve/x.
const encodedTraversalPath = "/api/providers/..%2Fskills%2Fserve%2Fx"

// TestPluginRequestPathIsRawPath verifies plugins receive the raw path the router
// dispatched on, not the decoded and normalized ctx.Path(), so a plugin deciding by
// path cannot be fooled by an encoded traversal.
func TestPluginRequestPathIsRawPath(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	ctx.Request.SetRequestURI(encodedTraversalPath)
	if got := string(ctx.Path()); got == encodedTraversalPath {
		t.Fatalf("test premise broken: ctx.Path() did not normalize, got %q", got)
	}

	req := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(req)
	fasthttpToHTTPRequest(ctx, req)
	if req.Path != encodedTraversalPath {
		t.Errorf("fasthttpToHTTPRequest Path = %q, want raw %q", req.Path, encodedTraversalPath)
	}

	streamReq := lib.BuildHTTPRequestFromFastHTTP(ctx)
	defer schemas.ReleaseHTTPRequest(streamReq)
	if streamReq.Path != encodedTraversalPath {
		t.Errorf("BuildHTTPRequestFromFastHTTP Path = %q, want raw %q", streamReq.Path, encodedTraversalPath)
	}
}

// TestApplyHTTPRequestToCtxAcceptsUnchangedEncodedPath verifies the plugin rewrite
// check compares like with like: an encoded path no plugin touched is not mistaken
// for a rewrite, while a real rewrite is still refused.
func TestApplyHTTPRequestToCtxAcceptsUnchangedEncodedPath(t *testing.T) {
	newCtx := func() *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodGet)
		ctx.Request.SetRequestURI(encodedTraversalPath)
		return ctx
	}

	ctx := newCtx()
	req := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(req)
	fasthttpToHTTPRequest(ctx, req)
	if !applyHTTPRequestToCtx(ctx, req) {
		t.Fatalf("unchanged encoded path was treated as a rewrite, status=%d", ctx.Response.StatusCode())
	}

	ctx = newCtx()
	req.Path = "/api/skills/serve/x"
	if applyHTTPRequestToCtx(ctx, req) {
		t.Fatal("a plugin rewrite to the normalized path must be refused")
	}
}

// BenchmarkApplyHTTPRequestToCtxRemovals measures writing a transport plugin's request back to
// fasthttp on a request with eight headers and two query parameters: unchanged, the common case,
// and with one header and one query parameter removed. Request setup runs with the timer stopped.
func BenchmarkApplyHTTPRequestToCtxRemovals(b *testing.B) {
	newCtx := func() *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("/v1/chat/completions?api-version=2026-07-15&trace=1")
		for i := 0; i < 8; i++ {
			ctx.Request.Header.Set(fmt.Sprintf("X-Header-%d", i), "value")
		}
		return ctx
	}
	for _, tc := range []struct {
		name   string
		remove bool
	}{{"unchanged", false}, {"one-header-one-query-removed", true}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			req := schemas.AcquireHTTPRequest()
			defer schemas.ReleaseHTTPRequest(req)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				ctx := newCtx()
				clear(req.Headers)
				clear(req.Query)
				fasthttpToHTTPRequest(ctx, req)
				if tc.remove {
					delete(req.Headers, "X-Header-3")
					delete(req.Query, "trace")
				}
				b.StartTimer()
				if !applyHTTPRequestToCtx(ctx, req) {
					b.Fatal("apply refused an unchanged path")
				}
			}
		})
	}
}

// BenchmarkTransportInterceptorMiddlewareBody measures what the transport plugin phases cost per
// request body: a 17 MB multipart upload (over fasthttp's in-memory limit, so its file sits in a
// temp file) and a small JSON body, the common case. The handler reads the uploaded file the way
// the Files API parser does. Request setup runs with the timer stopped.
func BenchmarkTransportInterceptorMiddlewareBody(b *testing.B) {
	config := preAuthTestConfig(&fakeBodyPlugin{})
	chain := TransportPreAuthInterceptorMiddleware(config)(TransportInterceptorMiddleware(config)(func(ctx *fasthttp.RequestCtx) {
		form, err := ctx.MultipartForm()
		if err != nil {
			return
		}
		f, err := form.File["file"][0].Open()
		if err != nil {
			b.Fatal(err)
		}
		f.Close()
	}))
	b.Run("multipart-17MB", func(b *testing.B) {
		raw := multipartUploadTestRequest(b, 17<<20)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			ctx := multipartUploadTestCtx(b, raw)
			b.StartTimer()
			chain(ctx)
			b.StopTimer()
			ctx.Request.Reset()
			b.StartTimer()
		}
	})
	b.Run("json-small", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			ctx := preAuthTestCtx()
			b.StartTimer()
			chain(ctx)
		}
	})
}

type failingStreamReader struct {
	err error
}

func (r failingStreamReader) Read([]byte) (int, error) {
	return 0, r.err
}

// TestRequestBodyMiddleware_MaterializesKnownLengthStream pins that known-length
// non-multipart streamed bodies (including >64 KB payloads) are materialized via
// BodyWriteTo + SetBodyRaw so IsBodyStream is cleared before any downstream Body() call.
func TestRequestBodyMiddleware_MaterializesKnownLengthStream(t *testing.T) {
	largePayload := []byte(`{"model":"openai/gpt-4o-mini","prompt":"` + strings.Repeat("x", 80<<10) + `"}`)

	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{name: "over 64KB read buffer", payload: largePayload},
		{name: "small non-empty", payload: []byte(`{"ok":true}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wasStream bool
			var hadBodyStream bool
			var gotBody []byte

			handler := RequestBodyMiddleware(nil)(func(ctx *fasthttp.RequestCtx) {
				wasStream = ctx.Request.IsBodyStream()
				hadBodyStream = ctx.RequestBodyStream() != nil
				gotBody = append([]byte(nil), ctx.Request.Body()...)
				ctx.SetStatusCode(fasthttp.StatusOK)
			})

			req := &fasthttp.Request{}
			req.SetRequestURI("http://bifrost/v1/chat/completions")
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.SetBody(tc.payload)

			resp := serveStreamingRequest(t, handler, 10<<20, req)
			if resp.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("status = %d (%s), want 200", resp.StatusCode(), resp.Body())
			}
			if wasStream || hadBodyStream {
				t.Fatalf("downstream still saw active body stream (IsBodyStream=%v, RequestBodyStream!=nil=%v)", wasStream, hadBodyStream)
			}
			if !bytes.Equal(gotBody, tc.payload) {
				t.Fatalf("handler got %d bytes, want %d", len(gotBody), len(tc.payload))
			}
		})
	}

	t.Run("zero length stream", func(t *testing.T) {
		var wasStream bool
		var gotLen int
		handler := RequestBodyMiddleware(nil)(func(ctx *fasthttp.RequestCtx) {
			wasStream = ctx.Request.IsBodyStream()
			gotLen = len(ctx.Request.Body())
			ctx.SetStatusCode(fasthttp.StatusOK)
		})

		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.Header.SetContentLength(0)
		ctx.Request.SetBodyStream(bytes.NewReader(nil), 0)

		handler(ctx)
		if ctx.Response.StatusCode() != fasthttp.StatusOK {
			t.Fatalf("status = %d, want 200", ctx.Response.StatusCode())
		}
		if wasStream || gotLen != 0 {
			t.Fatalf("wasStream=%v gotLen=%d, want false and 0", wasStream, gotLen)
		}
	})
}

// TestRequestBodyMiddleware_StreamErrorAndIncompleteBody verifies that stream
// read errors are surfaced even when len(err.Error()) matches Content-Length, and
// truncated streams are rejected with 400 and Connection: close.
func TestRequestBodyMiddleware_StreamErrorAndIncompleteBody(t *testing.T) {
	t.Run("read error matching content length", func(t *testing.T) {
		streamErr := errors.New("boom123456") // len == 10
		handlerRan := false
		handler := RequestBodyMiddleware(nil)(func(*fasthttp.RequestCtx) {
			handlerRan = true
		})

		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.Header.SetContentLength(len(streamErr.Error()))
		ctx.Request.SetBodyStream(failingStreamReader{err: streamErr}, len(streamErr.Error()))

		handler(ctx)
		if handlerRan {
			t.Fatal("handler should not run on failed stream read")
		}
		if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
			t.Fatalf("status = %d, want 400", ctx.Response.StatusCode())
		}
		if !ctx.Response.ConnectionClose() {
			t.Fatal("expected Connection: close on stream read error")
		}
		if !strings.Contains(string(ctx.Response.Body()), streamErr.Error()) {
			t.Fatalf("expected error %q in response body, got %s", streamErr.Error(), ctx.Response.Body())
		}
	})

	t.Run("truncated stream", func(t *testing.T) {
		handlerRan := false
		handler := RequestBodyMiddleware(nil)(func(*fasthttp.RequestCtx) {
			handlerRan = true
		})

		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.Header.SetContentLength(10)
		ctx.Request.SetBodyStream(strings.NewReader("short"), 10)

		handler(ctx)
		if handlerRan {
			t.Fatal("handler should not run on incomplete stream")
		}
		if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
			t.Fatalf("status = %d, want 400", ctx.Response.StatusCode())
		}
		if !ctx.Response.ConnectionClose() {
			t.Fatal("expected Connection: close on incomplete stream")
		}
	})
}

type delayedBodySliceReader struct {
	body    []byte
	offset  int
	release chan struct{}
	once    bool
}

func (r *delayedBodySliceReader) Read(p []byte) (int, error) {
	if !r.once {
		<-r.release
		r.once = true
	}
	if r.offset >= len(r.body) {
		return 0, io.EOF
	}
	n := copy(p, r.body[r.offset:])
	r.offset += n
	return n, nil
}

// TestRequestBodyMiddleware_BodySurvivesPastHandlerReturn verifies that
// Request.Body() slices remain owned by fasthttp.Request after the handler
// returns, so a subsequent concurrent request cannot reuse the pool buffer and
// overwrite an active streaming response's parsed request body.
func TestRequestBodyMiddleware_BodySurvivesPastHandlerReturn(t *testing.T) {
	prevProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prevProcs)

	bodyA := []byte(`{"prompt":"` + strings.Repeat("A", 2048) + `"}`)
	bodyB := []byte(`{"prompt":"` + strings.Repeat("B", 2048) + `"}`)

	reqAInStream := make(chan struct{})
	releaseA := make(chan struct{})
	var reqCount atomic.Int32

	mw := RequestBodyMiddleware(nil)(func(ctx *fasthttp.RequestCtx) {
		if reqCount.Add(1) == 1 {
			aliased := ctx.Request.Body()
			ctx.SetStatusCode(fasthttp.StatusOK)
			ctx.Response.SetBodyStream(&delayedBodySliceReader{
				body:    aliased,
				release: releaseA,
			}, len(aliased))
			return
		}
		got := ctx.Request.Body()
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBody(got)
	})

	handler := func(ctx *fasthttp.RequestCtx) {
		isFirst := reqCount.Load() == 0
		mw(ctx)
		if isFirst {
			close(reqAInStream)
		}
	}

	ln := fasthttputil.NewInmemoryListener()
	srv := &fasthttp.Server{
		Handler:                      handler,
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           10 << 20,
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(ln)
	}()
	client := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return ln.Dial() }}
	t.Cleanup(func() {
		client.CloseIdleConnections()
		_ = srv.Shutdown()
		<-served
		_ = ln.Close()
	})

	type result struct {
		status int
		body   []byte
		err    error
	}
	resACh := make(chan result, 1)
	go func() {
		reqA := fasthttp.AcquireRequest()
		respA := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(reqA)
		defer fasthttp.ReleaseResponse(respA)
		reqA.SetRequestURI("http://bifrost/v1/chat/completions")
		reqA.Header.SetMethod(fasthttp.MethodPost)
		reqA.Header.SetContentType("application/json")
		reqA.SetBody(bodyA)
		err := client.Do(reqA, respA)
		resACh <- result{status: respA.StatusCode(), body: append([]byte(nil), respA.Body()...), err: err}
	}()

	select {
	case <-reqAInStream:
	case <-time.After(5 * time.Second):
		close(releaseA)
		t.Fatal("timed out waiting for request A middleware to return")
	}

	reqB := fasthttp.AcquireRequest()
	respB := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(reqB)
	defer fasthttp.ReleaseResponse(respB)
	reqB.SetRequestURI("http://bifrost/v1/chat/completions")
	reqB.Header.SetMethod(fasthttp.MethodPost)
	reqB.Header.SetContentType("application/json")
	reqB.SetBody(bodyB)
	if err := client.Do(reqB, respB); err != nil {
		close(releaseA)
		t.Fatalf("request B failed: %v", err)
	}
	if respB.StatusCode() != fasthttp.StatusOK || !bytes.Equal(respB.Body(), bodyB) {
		close(releaseA)
		t.Fatalf("request B mismatch: status=%d len=%d", respB.StatusCode(), len(respB.Body()))
	}

	close(releaseA)
	resA := <-resACh
	if resA.err != nil {
		t.Fatalf("request A failed: %v", resA.err)
	}
	if resA.status != fasthttp.StatusOK {
		t.Fatalf("request A status = %d, want 200", resA.status)
	}
	if !bytes.Equal(resA.body, bodyA) {
		t.Fatalf("request A streamed body corrupted after handler return (got %q..., want %q...)", resA.body[:min(32, len(resA.body))], bodyA[:min(32, len(bodyA))])
	}
}

// TestRequestBodyMiddleware_LargeDeclaredContentLengthDoesNotPreallocate verifies
// that a client declaring a multi-megabyte Content-Length and failing/stalling after
// a small prefix does not force upfront allocation of the declared body size.
func TestRequestBodyMiddleware_LargeDeclaredContentLengthDoesNotPreallocate(t *testing.T) {
	const declaredSize = 64 << 20
	handlerRan := false
	handler := RequestBodyMiddleware(nil)(func(*fasthttp.RequestCtx) {
		handlerRan = true
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.Header.SetContentType("application/json")
	ctx.Request.Header.SetContentLength(declaredSize)
	ctx.Request.SetBodyStream(strings.NewReader(`{"prefix":`), declaredSize)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	handler(ctx)
	runtime.ReadMemStats(&after)

	if handlerRan {
		t.Fatal("handler should not run on truncated large stream")
	}
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("status = %d, want 400", ctx.Response.StatusCode())
	}
	if !ctx.Response.ConnectionClose() {
		t.Fatal("expected Connection: close on incomplete stream")
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= declaredSize/2 {
		t.Fatalf("allocated %d bytes for stalled %d-byte Content-Length, want bounded initial reservation", allocated, declaredSize)
	}
}

// BenchmarkRequestBodyMiddleware measures known-length JSON request processing through
// RequestBodyMiddleware on a streaming fasthttp server (StreamRequestBody: true) with
// the production body-buffer pool limit applied.
func BenchmarkRequestBodyMiddleware(b *testing.B) {
	maxBody := requestBodyCap(nil)
	lib.ApplyBodyBufferPoolLimit(nil, maxBody)
	b.Cleanup(func() {
		fasthttp.SetBodySizePoolLimit(lib.BodyBufferPoolLimitDisabled, lib.BodyBufferPoolLimitDisabled)
	})

	sizes := []struct {
		name string
		size int
	}{
		{name: "1KB", size: 1 << 10},
		{name: "64KB", size: 64 << 10},
		{name: "1MB", size: 1 << 20},
		{name: "5MB", size: 5 << 20},
	}

	handler := RequestBodyMiddleware(nil)(func(ctx *fasthttp.RequestCtx) {
		_ = ctx.Request.Body()
		ctx.SetStatusCode(fasthttp.StatusOK)
	})

	ln := fasthttputil.NewInmemoryListener()
	srv := &fasthttp.Server{
		Handler:                      handler,
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		MaxRequestBodySize:           maxBody,
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(ln)
	}()
	client := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return ln.Dial() }}
	b.Cleanup(func() {
		client.CloseIdleConnections()
		_ = srv.Shutdown()
		<-served
		_ = ln.Close()
	})

	for _, tc := range sizes {
		payload := make([]byte, tc.size)
		prefix := []byte(`{"prompt":"`)
		copy(payload, prefix)
		for i := len(prefix); i < len(payload)-2; i++ {
			payload[i] = 'a'
		}
		payload[len(payload)-2] = '"'
		payload[len(payload)-1] = '}'

		b.Run(tc.name, func(b *testing.B) {
			req := fasthttp.AcquireRequest()
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseRequest(req)
			defer fasthttp.ReleaseResponse(resp)
			req.SetRequestURI("http://bifrost/v1/chat/completions")
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.SetBody(payload)

			// Warm connection and pool
			if err := client.Do(req, resp); err != nil || resp.StatusCode() != fasthttp.StatusOK {
				b.Fatalf("warmup failed: status=%d err=%v", resp.StatusCode(), err)
			}

			b.SetBytes(int64(tc.size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp.Reset()
				if err := client.Do(req, resp); err != nil {
					b.Fatalf("request failed: %v", err)
				}
				if resp.StatusCode() != fasthttp.StatusOK {
					b.Fatalf("status = %d, want 200", resp.StatusCode())
				}
			}
		})
	}
}

// With inference auth off the gateway answers anyone who can route to it, on the
// assumption that network position is the control. A web page open in a browser
// on that network has the same position, so a browser request (one carrying an
// Origin header) reaches an inference route only from the gateway's own origin,
// a localhost origin, or an origin the operator listed by name. The bare "*"
// does not count. Non-browser clients and deployments that require a credential
// are unaffected.
func TestRefuseCrossOriginOnOpenInference(t *testing.T) {
	tests := []struct {
		name        string
		enforceAuth bool
		allowed     []string
		origin      string
		host        string
		proto       string // X-Forwarded-Proto, when a proxy in front terminates TLS
		wantStatus  int
	}{
		{name: "no origin header passes", allowed: []string{"*"}, origin: "", host: "gateway.internal:8080", wantStatus: fasthttp.StatusOK},
		// http://host and https://host are different origins. A gateway reached over HTTPS does
		// not take a plain-http page on its own host for its own origin.
		{name: "a plain-http page on an https gateway's host is refused", allowed: []string{"*"}, origin: "http://gateway.example", host: "gateway.example", proto: "https", wantStatus: fasthttp.StatusForbidden},
		{name: "the https gateway's own origin passes", allowed: []string{"*"}, origin: "https://gateway.example", host: "gateway.example", proto: "https", wantStatus: fasthttp.StatusOK},
		// A proxy that terminates TLS without saying so leaves the request looking like http.
		// The dashboard's https origin is still its own.
		{name: "an https origin passes when the proxy does not report the scheme", allowed: []string{"*"}, origin: "https://gateway.example", host: "gateway.example", wantStatus: fasthttp.StatusOK},
		{name: "another site is refused under the wildcard", allowed: []string{"*"}, origin: "https://example.com", host: "gateway.internal:8080", wantStatus: fasthttp.StatusForbidden},
		{name: "another site is refused with no origins configured", allowed: nil, origin: "https://example.com", host: "gateway.internal:8080", wantStatus: fasthttp.StatusForbidden},
		{name: "the gateway's own origin passes", allowed: []string{"*"}, origin: "http://gateway.internal:8080", host: "gateway.internal:8080", wantStatus: fasthttp.StatusOK},
		{name: "a localhost origin passes", allowed: []string{"*"}, origin: "http://localhost:3000", host: "gateway.internal:8080", wantStatus: fasthttp.StatusOK},
		{name: "an origin listed by name passes", allowed: []string{"*", "https://app.example.com"}, origin: "https://app.example.com", host: "gateway.internal:8080", wantStatus: fasthttp.StatusOK},
		{name: "a listed wildcard pattern passes", allowed: []string{"https://*.example.com"}, origin: "https://app.example.com", host: "gateway.internal:8080", wantStatus: fasthttp.StatusOK},
		{name: "with auth enforced the configured origins apply as before", enforceAuth: true, allowed: []string{"*"}, origin: "https://example.com", host: "gateway.internal:8080", wantStatus: fasthttp.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{EnforceAuthOnInference: tt.enforceAuth, AllowedOrigins: tt.allowed}})
			reached := false
			handler := RefuseCrossOriginOnOpenInference(config)(func(ctx *fasthttp.RequestCtx) {
				reached = true
				ctx.SetStatusCode(fasthttp.StatusOK)
			})
			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.SetRequestURI("/v1/chat/completions")
			req.Header.SetHost(tt.host)
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			if tt.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tt.proto)
			}
			var ctx fasthttp.RequestCtx
			ctx.Init(&req, nil, nil)
			handler(&ctx)
			if got := ctx.Response.StatusCode(); got != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", got, tt.wantStatus, ctx.Response.Body())
			}
			if reached != (tt.wantStatus == fasthttp.StatusOK) {
				t.Fatalf("next handler reached = %v", reached)
			}
		})
	}
}

// The origin rule runs on every inference request. A request with no Origin header, which
// is every SDK, CLI and server call, pays one header lookup.
func BenchmarkRefuseCrossOriginOnOpenInference(b *testing.B) {
	cases := []struct {
		name        string
		enforceAuth bool
		origin      string
	}{
		{"no_origin", false, ""},
		{"same_origin_auth_off", false, "http://bifrost.internal:8080"},
		{"listed_origin_auth_off", false, "https://app.example.com"},
		{"origin_auth_enforced", true, "https://example.com"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			config := libtest.WithSettings(b, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{EnforceAuthOnInference: tc.enforceAuth, AllowedOrigins: []string{"*", "https://app.example.com"}}})
			handler := RefuseCrossOriginOnOpenInference(config)(func(*fasthttp.RequestCtx) {})
			// fasthttp reuses one RequestCtx per connection; so does the benchmark.
			ctx := &fasthttp.RequestCtx{}
			b.ReportAllocs()
			for b.Loop() {
				ctx.Request.Reset()
				ctx.Response.Reset()
				ctx.Request.SetRequestURI("/v1/chat/completions")
				ctx.Request.Header.SetHost("bifrost.internal:8080")
				if tc.origin != "" {
					ctx.Request.Header.Set("Origin", tc.origin)
				}
				handler(ctx)
				if ctx.Response.StatusCode() == fasthttp.StatusForbidden {
					b.Fatalf("%s was refused: %s", tc.name, ctx.Response.Body())
				}
			}
		})
	}
}

// cookieOriginSessionStore answers the session lookups the dashboard cookie paths make: the
// token "admin-session" is a live session, every other token is unknown. DeleteSession
// records the token it was asked to drop, so a logout that should be refused can be shown to
// leave the session alone. The embedded interface makes any other store access fail loudly.
type cookieOriginSessionStore struct {
	configstore.ConfigStore
	deleted []string
}

// GetSession returns a live session for "admin-session" and nothing for any other token.
func (s *cookieOriginSessionStore) GetSession(_ context.Context, token string) (*tables.SessionsTable, error) {
	if token == "admin-session" {
		return &tables.SessionsTable{Token: token, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	return nil, nil
}

// DeleteSession records the token so tests can assert whether a logout ran.
func (s *cookieOriginSessionStore) DeleteSession(_ context.Context, token string) error {
	s.deleted = append(s.deleted, token)
	return nil
}

// cookieOriginCase is one row of the browser-origin decision table for requests whose
// authority comes from a session cookie. host overrides the default gateway Host header.
// wantUnsafe is the expected answer for a state-changing request (POST); wantUpgrade is the
// expected answer for a cookie-backed GET WebSocket upgrade.
type cookieOriginCase struct {
	name        string
	host        string
	origin      string
	fetchSite   string
	wantUnsafe  bool
	wantUpgrade bool
}

// cookieOriginGatewayHost is the Host the gateway is reached at in the decision-table cases.
const cookieOriginGatewayHost = "bifrost.corp.example:8080"

// fetchSiteOtherSite is the Sec-Fetch-Site value a browser sends for a request a page on another
// site made.
const fetchSiteOtherSite = "cross-site"

// cookieOriginAllowedOrigins is client_config.allowed_origins in the decision-table cases:
// the bare "*" default must not count as naming an origin; the console origin is listed exactly.
var cookieOriginAllowedOrigins = []string{"*", "https://console.corp.example"}

// cookieOriginCases is the decision table from the design (Origin, Sec-Fetch-Site -> result).
// A row with wantUnsafe false is a request a page on another origin can send; today the
// cookie lets it through, so those rows fail until the browser-origin check lands.
var cookieOriginCases = []cookieOriginCase{
	{name: "Origin null", origin: "null", wantUnsafe: false, wantUpgrade: false},
	{name: "Origin null with same-origin fetch metadata", origin: "null", fetchSite: "same-origin", wantUnsafe: false, wantUpgrade: false},
	{name: "Vite dev proxy (changeOrigin rewrites Host to the target, forwards the page Origin; the page and the call share localhost:3000, so Sec-Fetch-Site same-origin)", host: "localhost:8080", origin: "http://localhost:3000", fetchSite: "same-origin", wantUnsafe: true, wantUpgrade: true},
	{name: "reverse proxy that rewrites Host to an internal name, page on a non-localhost origin, Sec-Fetch-Site same-origin", host: "bifrost-internal:8080", origin: "https://bifrost.corp.example", fetchSite: "same-origin", wantUnsafe: true, wantUpgrade: true},
	{name: "Sec-Fetch-Site same-origin without Origin", fetchSite: "same-origin", wantUnsafe: true, wantUpgrade: true},
	{name: "own origin", origin: "http://bifrost.corp.example:8080", wantUnsafe: true, wantUpgrade: true},
	{name: "own origin with same-site fetch metadata", origin: "http://bifrost.corp.example:8080", fetchSite: "same-site", wantUnsafe: true, wantUpgrade: true},
	{name: "explicitly allowed origin (exact)", origin: "https://console.corp.example", fetchSite: fetchSiteOtherSite, wantUnsafe: true, wantUpgrade: true},
	{name: "direct call from another localhost port (a page on localhost:5173 calling localhost:8080 is same-site, not same-origin)", host: "localhost:8080", origin: "http://localhost:5173", fetchSite: "same-site", wantUnsafe: false, wantUpgrade: false},
	{name: "sibling subdomain", origin: "http://wiki.corp.example:8080", fetchSite: "same-site", wantUnsafe: false, wantUpgrade: false},
	{name: "origin covered only by the bare wildcard", origin: "https://other.example", fetchSite: fetchSiteOtherSite, wantUnsafe: false, wantUpgrade: false},
	{name: "no Origin and no fetch metadata (non-browser client)", wantUnsafe: true, wantUpgrade: true},
	{name: "no Origin, Sec-Fetch-Site same-site", fetchSite: "same-site", wantUnsafe: false, wantUpgrade: false},
	{name: "no Origin, Sec-Fetch-Site from another site", fetchSite: fetchSiteOtherSite, wantUnsafe: false, wantUpgrade: false},
	{name: "no Origin, unrecognized Sec-Fetch-Site", fetchSite: "bogus", wantUnsafe: false, wantUpgrade: false},
	{name: "no Origin, Sec-Fetch-Site none", fetchSite: "none", wantUnsafe: false, wantUpgrade: true},
}

// apply writes the row's Host, Origin and Sec-Fetch-Site onto ctx.
func (tc cookieOriginCase) apply(ctx *fasthttp.RequestCtx) {
	host := tc.host
	if host == "" {
		host = cookieOriginGatewayHost
	}
	ctx.Request.Header.SetHost(host)
	if tc.origin != "" {
		ctx.Request.Header.Set("Origin", tc.origin)
	}
	if tc.fetchSite != "" {
		ctx.Request.Header.Set("Sec-Fetch-Site", tc.fetchSite)
	}
}

// newCookieOriginAuthMiddleware returns an AuthMiddleware with dashboard auth enabled, the
// session store above and cookieOriginAllowedOrigins.
func newCookieOriginAuthMiddleware(store *cookieOriginSessionStore) *AuthMiddleware {
	SetLogger(&mockLogger{})
	am := &AuthMiddleware{store: store}
	am.UpdateAuthConfig(&configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("hashedpassword"),
		IsEnabled:     true,
	})
	am.UpdateAllowedOrigins(cookieOriginAllowedOrigins)
	return am
}

// assertSetupSessionRefusalRemedy checks that a refusal of a request whose credential was the
// setup session cookie names the setup token header as the remedy. The setup lock accepts that
// header and never an Authorization header, so advising one would not get the client through.
func assertSetupSessionRefusalRemedy(t *testing.T, ctx *fasthttp.RequestCtx) {
	t.Helper()
	body := string(ctx.Response.Body())
	if !strings.Contains(body, SetupTokenHeader) || strings.Contains(body, "Authorization") {
		t.Fatalf("setup-session refusal body %s; want it to name %s and not Authorization", body, SetupTokenHeader)
	}
}

// assertCookieOriginDecision checks a middleware decision against the expected answer: an
// allowed request reaches the handler, a refused one gets 403 and never reaches it.
func assertCookieOriginDecision(t *testing.T, ctx *fasthttp.RequestCtx, reached, want bool) {
	t.Helper()
	status := ctx.Response.StatusCode()
	if want {
		if !reached {
			t.Fatalf("same-origin or non-browser request was refused: status %d, body %s", status, ctx.Response.Body())
		}
		return
	}
	if reached {
		t.Fatalf("request from another origin reached the handler with the session cookie as its credential (status %d); want 403 before the handler", status)
	}
	if status != fasthttp.StatusForbidden {
		t.Fatalf("request from another origin: status %d, want 403 (body %s)", status, ctx.Response.Body())
	}
}

// TestAuthMiddleware_CookieSessionBrowserOrigin_APIWrite runs the decision table through the
// AuthMiddleware cookie branch on every unsafe method the dashboard writes with: POST
// /api/mcp/client (the route a page uses to register a stdio MCP client), POST
// /api/session/ws-ticket (trades the cookie for a WebSocket ticket), PUT /api/config, DELETE of a
// virtual key, PATCH, and the OAuth consent submit (PUT /api/oauth2/consent/flows/{id}), which a
// dashboard session authorizes for session-mode consent.
func TestAuthMiddleware_CookieSessionBrowserOrigin_APIWrite(t *testing.T) {
	for _, route := range []struct{ method, path string }{
		{fasthttp.MethodPost, "/api/mcp/client"},
		{fasthttp.MethodPost, "/api/session/ws-ticket"},
		{fasthttp.MethodPut, "/api/config"},
		{fasthttp.MethodDelete, "/api/governance/virtual-keys/vk-1"},
		{fasthttp.MethodPatch, "/api/providers/openai"},
		{fasthttp.MethodPut, "/api/oauth2/consent/flows/flow-1"},
	} {
		path := route.path
		if route.method != fasthttp.MethodPost {
			path = route.method + " " + route.path
		}
		for _, tc := range cookieOriginCases {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				am := newCookieOriginAuthMiddleware(&cookieOriginSessionStore{})
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.Header.SetMethod(route.method)
				ctx.Request.SetRequestURI(route.path)
				ctx.Request.Header.SetCookie("token", "admin-session")
				tc.apply(ctx)
				reached := false
				am.APIMiddleware()(func(*fasthttp.RequestCtx) { reached = true })(ctx)
				assertCookieOriginDecision(t, ctx, reached, tc.wantUnsafe)
			})
		}
	}
}

// TestAuthMiddleware_CookieSessionBrowserOrigin_Unaffected pins the requests the check must
// leave alone because something other than the session cookie is their credential: a Bearer
// session with an incidental cookie, Basic admin credentials, a request an earlier middleware
// already authenticated with an API key, the legacy ?token= WebSocket upgrade, and the setup
// token header. It also pins a cookie GET read and a request with no credential at all. Each
// passes before the check existed and must keep passing.
func TestAuthMiddleware_CookieSessionBrowserOrigin_Unaffected(t *testing.T) {
	passwordHash, err := encrypt.Hash("password")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, method, uri string
		origin            string
		cookie, bearer    bool
		upgrade           bool
		setup             func(am *AuthMiddleware, ctx *fasthttp.RequestCtx)
		setupLock         bool
		wantReached       bool
		wantStatus        int
	}{
		{name: "Bearer session with incidental cookie, other-origin POST", method: fasthttp.MethodPost, uri: "/api/mcp/client", cookie: true, bearer: true, wantReached: true},
		{name: "Bearer session without cookie, other-origin POST", method: fasthttp.MethodPost, uri: "/api/mcp/client", bearer: true, wantReached: true},
		{name: "cookie session, other-origin GET read", method: fasthttp.MethodGet, uri: "/api/mcp/clients", cookie: true, wantReached: true},
		{name: "no credential, other-origin POST stays 401", method: fasthttp.MethodPost, uri: "/api/mcp/client", wantStatus: fasthttp.StatusUnauthorized},
		{name: "Basic admin credentials with incidental cookie, other-origin POST", method: fasthttp.MethodPost, uri: "/api/mcp/client", cookie: true, wantReached: true,
			setup: func(am *AuthMiddleware, ctx *fasthttp.RequestCtx) {
				am.UpdateAuthConfig(&configstore.AuthConfig{AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar(passwordHash), IsEnabled: true})
				ctx.Request.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("admin:password")))
			}},
		{name: "API key authenticated upstream with incidental cookie, other-origin POST", method: fasthttp.MethodPost, uri: "/api/mcp/client", cookie: true, wantReached: true,
			setup: func(_ *AuthMiddleware, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue(schemas.IsAPIKeyAuthContextKey, true)
			}},
		{name: "legacy ?token= WebSocket upgrade with incidental cookie, other origin", method: fasthttp.MethodGet, uri: "/ws?token=admin-session", cookie: true, upgrade: true, wantReached: true},
		{name: "setup token header with a setup session cookie, another localhost port", method: fasthttp.MethodPost, uri: "/api/providers", origin: "http://localhost:5173", setupLock: true, wantReached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			am := newCookieOriginAuthMiddleware(&cookieOriginSessionStore{})
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(tc.method)
			ctx.Request.SetRequestURI(tc.uri)
			ctx.Request.Header.SetHost(cookieOriginGatewayHost)
			origin := tc.origin
			if origin == "" {
				origin = "https://other.example"
			}
			ctx.Request.Header.Set("Origin", origin)
			ctx.Request.Header.Set("Sec-Fetch-Site", fetchSiteOtherSite)
			if tc.cookie {
				ctx.Request.Header.SetCookie("token", "admin-session")
			}
			if tc.bearer {
				ctx.Request.Header.Set("Authorization", "Bearer admin-session")
			}
			if tc.upgrade {
				ctx.Request.Header.Set("Upgrade", "websocket")
				ctx.Request.Header.Set("Connection", "Upgrade")
			}
			if tc.setup != nil {
				tc.setup(am, ctx)
			}
			reached := false
			if tc.setupLock {
				am = newSetupLockedAuthMiddleware("s3cret", nil)
				am.UpdateAllowedOrigins(cookieOriginAllowedOrigins)
				cookie, _, err := am.IssueSetupSession(time.Now())
				if err != nil {
					t.Fatal(err)
				}
				ctx.Request.Header.SetCookie(SetupSessionCookie, cookie)
				ctx.Request.Header.Set(SetupTokenHeader, "s3cret")
				reached = runOSSAPIChain(am, ctx)
			} else {
				am.APIMiddleware()(func(*fasthttp.RequestCtx) { reached = true })(ctx)
			}
			if reached != tc.wantReached {
				t.Fatalf("handler reached = %v, want %v (status %d, body %s)", reached, tc.wantReached, ctx.Response.StatusCode(), ctx.Response.Body())
			}
			if !tc.wantReached && ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status %d, want %d", ctx.Response.StatusCode(), tc.wantStatus)
			}
		})
	}
}

// TestAuthMiddleware_CookieSessionBrowserOrigin_WebSocketUpgrade runs the decision table
// through the dashboard WebSocket branch, where the session cookie authenticates a GET
// upgrade to /ws. A ticket or ?token= upgrade carries its own credential and is not a row here.
func TestAuthMiddleware_CookieSessionBrowserOrigin_WebSocketUpgrade(t *testing.T) {
	for _, tc := range cookieOriginCases {
		t.Run(tc.name, func(t *testing.T) {
			am := newCookieOriginAuthMiddleware(&cookieOriginSessionStore{})
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodGet)
			ctx.Request.SetRequestURI("/ws")
			ctx.Request.Header.Set("Upgrade", "websocket")
			ctx.Request.Header.Set("Connection", "Upgrade")
			ctx.Request.Header.SetCookie("token", "admin-session")
			tc.apply(ctx)
			reached := false
			am.APIMiddleware()(func(*fasthttp.RequestCtx) { reached = true })(ctx)
			assertCookieOriginDecision(t, ctx, reached, tc.wantUpgrade)
		})
	}
}

// upgradeHeaderForm is one spelling of a WebSocket handshake's Connection and Upgrade headers.
// An empty value leaves the header unset.
type upgradeHeaderForm struct {
	name, connection, upgrade string
}

// upgradeHeaderForms are the Connection/Upgrade spellings the header-form tests send. Both
// headers are comma-separated token lists compared without regard to case, so "WebSocket" and
// "websocket, foo" name a WebSocket upgrade just as "websocket" does.
var upgradeHeaderForms = []upgradeHeaderForm{
	{name: "canonical", connection: "Upgrade", upgrade: "websocket"},
	{name: "websocket first of two tokens", connection: "Upgrade", upgrade: "websocket, foo"},
	{name: "websocket second of two tokens", connection: "Upgrade", upgrade: "foo, websocket"},
	{name: "mixed case", connection: "Upgrade", upgrade: "WebSocket"},
	{name: "padded with spaces", connection: "Upgrade", upgrade: " websocket "},
	{name: "Connection keep-alive and upgrade", connection: "keep-alive, upgrade", upgrade: "websocket"},
	{name: "no websocket token", connection: "Upgrade", upgrade: "h2c"},
	{name: "websocket without Connection upgrade", connection: "keep-alive", upgrade: "websocket"},
	{name: "websocket without Connection", upgrade: "websocket"},
	{name: "websocket as a token prefix", connection: "Upgrade", upgrade: "websocketx"},
	{name: "no upgrade headers"},
}

// apply sets the form's Connection and Upgrade headers on ctx.
func (f upgradeHeaderForm) apply(ctx *fasthttp.RequestCtx) {
	if f.connection != "" {
		ctx.Request.Header.Set("Connection", f.connection)
	}
	if f.upgrade != "" {
		ctx.Request.Header.Set("Upgrade", f.upgrade)
	}
}

// upgraderAccepts reports whether the gateway's WebSocket upgrader accepts a GET handshake to
// /ws carrying form's headers, with a valid version and key and any origin allowed. The
// upgrader's own origin check is disabled so only the header form decides.
func upgraderAccepts(t *testing.T, form upgradeHeaderForm) bool {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	ctx.Request.SetRequestURI("/ws")
	ctx.Request.Header.Set("Sec-WebSocket-Version", "13")
	ctx.Request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	form.apply(ctx)
	upgrader := websocket.FastHTTPUpgrader{CheckOrigin: func(*fasthttp.RequestCtx) bool { return true }}
	return upgrader.Upgrade(ctx, func(*websocket.Conn) {}) == nil
}

// TestAuthMiddleware_CookieSessionBrowserOrigin_UpgradeHeaderForms sends cookie-only GET
// handshakes to /ws from another origin and from the dashboard's own origin, in every header
// form, through the dashboard session branch and through the setup-session gate. A form the
// upgrader accepts is a WebSocket upgrade, so the request from another origin gets 403 before
// the handler; the same-origin request reaches it.
func TestAuthMiddleware_CookieSessionBrowserOrigin_UpgradeHeaderForms(t *testing.T) {
	SetLogger(&mockLogger{})
	otherOrigin := cookieOriginCase{origin: "https://other.example", fetchSite: fetchSiteOtherSite}
	sameOrigin := cookieOriginCase{origin: "http://" + cookieOriginGatewayHost, fetchSite: "same-origin"}
	for _, form := range upgradeHeaderForms {
		if !upgraderAccepts(t, form) {
			continue
		}
		for _, setup := range []bool{false, true} {
			for _, src := range []struct {
				name string
				tc   cookieOriginCase
				want bool
			}{{"other origin", otherOrigin, false}, {"same origin", sameOrigin, true}} {
				session := "dashboard session"
				if setup {
					session = "setup session"
				}
				t.Run(session+"/"+form.name+"/"+src.name, func(t *testing.T) {
					ctx := &fasthttp.RequestCtx{}
					ctx.Request.Header.SetMethod(fasthttp.MethodGet)
					ctx.Request.SetRequestURI("/ws")
					form.apply(ctx)
					src.tc.apply(ctx)
					var reached bool
					if setup {
						am := newSetupLockedAuthMiddleware("s3cret", nil)
						am.UpdateAllowedOrigins(cookieOriginAllowedOrigins)
						cookie, _, err := am.IssueSetupSession(time.Now())
						if err != nil {
							t.Fatal(err)
						}
						ctx.Request.Header.SetCookie(SetupSessionCookie, cookie)
						reached = runOSSAPIChain(am, ctx)
					} else {
						am := newCookieOriginAuthMiddleware(&cookieOriginSessionStore{})
						ctx.Request.Header.SetCookie("token", "admin-session")
						am.APIMiddleware()(func(*fasthttp.RequestCtx) { reached = true })(ctx)
					}
					assertCookieOriginDecision(t, ctx, reached, src.want)
				})
			}
		}
	}
}

// TestAuthMiddleware_UpgradeClassificationMatchesUpgrader checks, for every header form, that
// the middleware treats a cookie-only GET to /ws from another origin as a WebSocket upgrade
// (and refuses it with 403) exactly when the upgrader would accept the handshake, and as a safe
// GET (which reaches the handler) exactly when the upgrader would refuse it.
func TestAuthMiddleware_UpgradeClassificationMatchesUpgrader(t *testing.T) {
	for _, form := range upgradeHeaderForms {
		t.Run(form.name, func(t *testing.T) {
			accepts := upgraderAccepts(t, form)
			am := newCookieOriginAuthMiddleware(&cookieOriginSessionStore{})
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodGet)
			ctx.Request.SetRequestURI("/ws")
			ctx.Request.Header.SetHost(cookieOriginGatewayHost)
			ctx.Request.Header.Set("Origin", "https://other.example")
			ctx.Request.Header.Set("Sec-Fetch-Site", fetchSiteOtherSite)
			ctx.Request.Header.SetCookie("token", "admin-session")
			form.apply(ctx)
			reached := false
			am.APIMiddleware()(func(*fasthttp.RequestCtx) { reached = true })(ctx)
			if accepts == reached {
				t.Fatalf("upgrader accepts = %v but middleware reached handler = %v (status %d); the middleware must treat the request as an upgrade exactly when the upgrader accepts it", accepts, reached, ctx.Response.StatusCode())
			}
			if accepts && ctx.Response.StatusCode() != fasthttp.StatusForbidden {
				t.Fatalf("status %d, want 403", ctx.Response.StatusCode())
			}
		})
	}
}

// TestAuthMiddleware_CookieSessionBrowserOrigin_SetupSession runs the decision table through
// the setup-lock gate, where the setup session cookie stands in for the setup token while
// dashboard auth is not active, on a state-changing route and on a WebSocket upgrade.
func TestAuthMiddleware_CookieSessionBrowserOrigin_SetupSession(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, upgrade := range []bool{false, true} {
		for _, tc := range cookieOriginCases {
			name := "POST /api/providers/" + tc.name
			if upgrade {
				name = "GET /ws upgrade/" + tc.name
			}
			t.Run(name, func(t *testing.T) {
				am := newSetupLockedAuthMiddleware("s3cret", nil)
				am.UpdateAllowedOrigins(cookieOriginAllowedOrigins)
				cookie, _, err := am.IssueSetupSession(time.Now())
				if err != nil {
					t.Fatal(err)
				}
				ctx := &fasthttp.RequestCtx{}
				if upgrade {
					ctx.Request.Header.SetMethod(fasthttp.MethodGet)
					ctx.Request.SetRequestURI("/ws")
					ctx.Request.Header.Set("Upgrade", "websocket")
					ctx.Request.Header.Set("Connection", "Upgrade")
				} else {
					ctx.Request.Header.SetMethod(fasthttp.MethodPost)
					ctx.Request.SetRequestURI("/api/providers")
				}
				ctx.Request.Header.SetCookie(SetupSessionCookie, cookie)
				tc.apply(ctx)
				want := tc.wantUnsafe
				if upgrade {
					want = tc.wantUpgrade
				}
				assertCookieOriginDecision(t, ctx, runOSSAPIChain(am, ctx), want)
				if !want {
					assertSetupSessionRefusalRemedy(t, ctx)
				}
			})
		}
	}
}

// TestSetupLockMiddleware_OpenAPIOriginFilterAfterSetupCredential pins which requests still go
// through the auth-off management API origin filter after the setup lock let them in. A write or
// upgrade on the setup session cookie has had its origin judged by the cookie check, so the
// filter is skipped and a reverse proxy that rewrites Host works. A safe read on the cookie, and
// any request on the setup token header, were not judged by origin, so the filter still refuses
// an unlisted non-localhost Origin.
func TestSetupLockMiddleware_OpenAPIOriginFilterAfterSetupCredential(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tc := range []struct {
		name, method, origin, fetchSite string
		headerToken                     bool
		want                            bool
	}{
		{name: "cookie write behind a Host-rewriting proxy, Sec-Fetch-Site same-origin", method: fasthttp.MethodPost, origin: "https://bifrost.corp.example", fetchSite: "same-origin", want: true},
		{name: "cookie safe read from an unlisted origin", method: fasthttp.MethodGet, origin: "https://other.example", fetchSite: fetchSiteOtherSite, want: false},
		{name: "cookie safe read behind a Host-rewriting proxy keeps the open API filter", method: fasthttp.MethodGet, origin: "https://bifrost.corp.example", fetchSite: "same-origin", want: false},
		{name: "setup token header write from an unlisted origin", method: fasthttp.MethodPost, origin: "https://other.example", fetchSite: fetchSiteOtherSite, headerToken: true, want: false},
		{name: "setup token header write behind a Host-rewriting proxy keeps the open API filter", method: fasthttp.MethodPost, origin: "https://bifrost.corp.example", fetchSite: "same-origin", headerToken: true, want: false},
		{name: "setup token header write without Origin", method: fasthttp.MethodPost, headerToken: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			am := newSetupLockedAuthMiddleware("s3cret", nil)
			am.UpdateAllowedOrigins(cookieOriginAllowedOrigins)
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(tc.method)
			ctx.Request.SetRequestURI("/api/providers")
			ctx.Request.Header.SetHost("bifrost-internal:8080")
			if tc.origin != "" {
				ctx.Request.Header.Set("Origin", tc.origin)
			}
			if tc.fetchSite != "" {
				ctx.Request.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			if tc.headerToken {
				ctx.Request.Header.Set(SetupTokenHeader, "s3cret")
			} else {
				cookie, _, err := am.IssueSetupSession(time.Now())
				if err != nil {
					t.Fatal(err)
				}
				ctx.Request.Header.SetCookie(SetupSessionCookie, cookie)
			}
			assertCookieOriginDecision(t, ctx, runOSSAPIChain(am, ctx), tc.want)
		})
	}
}

// TestSessionLogout_CookieSessionBrowserOrigin runs the decision table through POST
// /api/session/logout, a whitelisted route whose handler reads the session cookie itself and
// deletes that session. A refused logout answers 403 and leaves the session in place.
func TestSessionLogout_CookieSessionBrowserOrigin(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tc := range cookieOriginCases {
		t.Run(tc.name, func(t *testing.T) {
			store := &cookieOriginSessionStore{}
			h := &SessionHandler{configStore: store, live: livestoretest.WithClientSettings(t, configstore.ClientConfig{AllowedOrigins: cookieOriginAllowedOrigins})}
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("/api/session/logout")
			ctx.Request.Header.SetCookie("token", "admin-session")
			tc.apply(ctx)
			h.logout(ctx)
			deleted := slices.Contains(store.deleted, "admin-session")
			if tc.wantUnsafe {
				if ctx.Response.StatusCode() != fasthttp.StatusOK || !deleted {
					t.Fatalf("same-origin logout: status %d, session deleted %v; want 200 and deleted (body %s)", ctx.Response.StatusCode(), deleted, ctx.Response.Body())
				}
				return
			}
			if deleted {
				t.Fatalf("other-origin logout deleted the cookie's session (status %d); want 403 and the session kept", ctx.Response.StatusCode())
			}
			if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
				t.Fatalf("other-origin logout: status %d, want 403", ctx.Response.StatusCode())
			}
			if body := string(ctx.Response.Body()); !strings.Contains(body, "send an Authorization header") {
				t.Fatalf("dashboard-session logout refusal body %s; want the Authorization header remedy", body)
			}
		})
	}

	// A logout with the token in the Authorization header carries its own credential and ends
	// that session from anywhere. Expiring the browser's cookies is a cookie write, so it
	// follows the cookie rule: a request from another origin leaves the cookies alone.
	bearerLogout := func(t *testing.T, authorization, origin, site string) (*fasthttp.RequestCtx, *cookieOriginSessionStore) {
		t.Helper()
		store := &cookieOriginSessionStore{}
		h := &SessionHandler{configStore: store, live: livestoretest.WithClientSettings(t, configstore.ClientConfig{AllowedOrigins: cookieOriginAllowedOrigins})}
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("/api/session/logout")
		ctx.Request.Header.SetHost(cookieOriginGatewayHost)
		ctx.Request.Header.Set("Authorization", authorization)
		ctx.Request.Header.SetCookie("token", "admin-session")
		ctx.Request.Header.SetCookie(SetupSessionCookie, "v1.123.abc.sig")
		ctx.Request.Header.Set("Origin", origin)
		ctx.Request.Header.Set("Sec-Fetch-Site", site)
		h.logout(ctx)
		return ctx, store
	}
	setCookies := func(ctx *fasthttp.RequestCtx) []string {
		var names []string
		ctx.Response.Header.VisitAllCookie(func(key, _ []byte) { names = append(names, string(key)) })
		slices.Sort(names)
		return names
	}
	t.Run("Bearer logout with incidental cookies, other origin, ends the session and keeps the cookies", func(t *testing.T) {
		ctx, store := bearerLogout(t, "Bearer admin-session", "https://other.example", fetchSiteOtherSite)
		if ctx.Response.StatusCode() != fasthttp.StatusOK || !slices.Contains(store.deleted, "admin-session") {
			t.Fatalf("Bearer logout: status %d, deleted %v; want 200 and deleted", ctx.Response.StatusCode(), store.deleted)
		}
		if got := setCookies(ctx); len(got) != 0 {
			t.Fatalf("other-origin Bearer logout expired cookies %v; want none", got)
		}
	})
	t.Run("logout with an Authorization value naming no session, other origin, keeps the cookies and the cookie's session", func(t *testing.T) {
		ctx, store := bearerLogout(t, "Bearer not-a-session", "https://other.example", fetchSiteOtherSite)
		if ctx.Response.StatusCode() != fasthttp.StatusOK || slices.Contains(store.deleted, "admin-session") {
			t.Fatalf("junk Bearer logout: status %d, deleted %v; want 200 and the cookie's session kept", ctx.Response.StatusCode(), store.deleted)
		}
		if got := setCookies(ctx); len(got) != 0 {
			t.Fatalf("other-origin junk Bearer logout expired cookies %v; want none", got)
		}
	})
	t.Run("Bearer logout with cookies, same-origin, ends the session and expires both cookies", func(t *testing.T) {
		ctx, store := bearerLogout(t, "Bearer admin-session", "http://"+cookieOriginGatewayHost, "same-origin")
		if ctx.Response.StatusCode() != fasthttp.StatusOK || !slices.Contains(store.deleted, "admin-session") {
			t.Fatalf("same-origin Bearer logout: status %d, deleted %v; want 200 and deleted", ctx.Response.StatusCode(), store.deleted)
		}
		if got, want := setCookies(ctx), []string{SetupSessionCookie, "token"}; !slices.Equal(got, want) {
			t.Fatalf("same-origin Bearer logout expired cookies %v; want %v", got, want)
		}
	})

	// Logout is idempotent: with no session cookie and no Authorization header there is no
	// session to end, so the handler only clears cookies and answers 200, whoever sent it.
	t.Run("logout with no session cookie, other origin", func(t *testing.T) {
		store := &cookieOriginSessionStore{}
		h := &SessionHandler{configStore: store, live: livestoretest.WithClientSettings(t, configstore.ClientConfig{AllowedOrigins: cookieOriginAllowedOrigins})}
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("/api/session/logout")
		ctx.Request.Header.SetHost(cookieOriginGatewayHost)
		ctx.Request.Header.Set("Origin", "https://other.example")
		ctx.Request.Header.Set("Sec-Fetch-Site", fetchSiteOtherSite)
		h.logout(ctx)
		if ctx.Response.StatusCode() != fasthttp.StatusOK || len(store.deleted) != 0 {
			t.Fatalf("cookie-less logout: status %d, deleted %v; want 200 and nothing deleted (body %s)", ctx.Response.StatusCode(), store.deleted, ctx.Response.Body())
		}
		set := 0
		ctx.Response.Header.VisitAllCookie(func(_, _ []byte) { set++ })
		if set != 0 {
			t.Fatalf("cookie-less logout set %d cookies; want none (nothing to expire)", set)
		}
	})

	// The setup session cookie is a browser credential too: a logout that carries only it is
	// checked the same way, and a refused one leaves the cookie alone.
	setupLogout := func(t *testing.T, origin, site string) *fasthttp.RequestCtx {
		t.Helper()
		store := &cookieOriginSessionStore{}
		h := &SessionHandler{configStore: store, live: livestoretest.WithClientSettings(t, configstore.ClientConfig{AllowedOrigins: cookieOriginAllowedOrigins})}
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("/api/session/logout")
		ctx.Request.Header.SetHost(cookieOriginGatewayHost)
		ctx.Request.Header.SetCookie(SetupSessionCookie, "v1.123.abc.sig")
		ctx.Request.Header.Set("Origin", origin)
		ctx.Request.Header.Set("Sec-Fetch-Site", site)
		h.logout(ctx)
		return ctx
	}
	expiresSetupCookie := func(ctx *fasthttp.RequestCtx) bool {
		found := false
		ctx.Response.Header.VisitAllCookie(func(key, _ []byte) {
			if string(key) == SetupSessionCookie {
				found = true
			}
		})
		return found
	}
	t.Run("setup-cookie logout, other origin, is refused and keeps the cookie", func(t *testing.T) {
		ctx := setupLogout(t, "https://other.example", fetchSiteOtherSite)
		if ctx.Response.StatusCode() != fasthttp.StatusForbidden || expiresSetupCookie(ctx) {
			t.Fatalf("other-origin setup logout: status %d, setup cookie expired %v; want 403 and the cookie kept", ctx.Response.StatusCode(), expiresSetupCookie(ctx))
		}
		assertSetupSessionRefusalRemedy(t, ctx)
	})
	t.Run("setup-cookie logout, same-origin, expires the cookie", func(t *testing.T) {
		ctx := setupLogout(t, "http://"+cookieOriginGatewayHost, "same-origin")
		if ctx.Response.StatusCode() != fasthttp.StatusOK || !expiresSetupCookie(ctx) {
			t.Fatalf("same-origin setup logout: status %d, setup cookie expired %v; want 200 and the cookie expired", ctx.Response.StatusCode(), expiresSetupCookie(ctx))
		}
	})
}

// TestPerUserCallbackRedirect_CookieSessionOtherSiteNavigation pins the MCP OAuth callback:
// the upstream authorization server redirects the browser back with a top-level
// GET, and the session cookie only picks the admin landing page over the public one. That is
// a safe-method navigation, outside the unsafe-method check, and must keep working.
func TestPerUserCallbackRedirect_CookieSessionOtherSiteNavigation(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &cookieOriginSessionStore{}
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	ctx.Request.SetRequestURI("/api/oauth/callback?code=x&state=y")
	ctx.Request.Header.SetHost(cookieOriginGatewayHost)
	ctx.Request.Header.Set("Sec-Fetch-Site", fetchSiteOtherSite)
	ctx.Request.Header.SetCookie("token", "admin-session")
	got := perUserCallbackRedirect(ctx, store, "", true, "", "client-1")
	if !strings.HasSuffix(got, "/workspace/mcp-sessions?completed=1") {
		t.Fatalf("admin landing after a OAuth callback from another site = %q, want the sessions list", got)
	}
}

// TestDashboardWebSocket_CookieSessionBrowserOrigin_RealUpgrade dials the real /ws route
// behind APIMiddleware over TCP with the session cookie. The upgrader trusts every localhost
// origin, so a page on another localhost port completes the handshake today; the own-origin
// control must keep upgrading.
func TestDashboardWebSocket_CookieSessionBrowserOrigin_RealUpgrade(t *testing.T) {
	SetLogger(&mockLogger{})
	am := newCookieOriginAuthMiddleware(&cookieOriginSessionStore{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, err := NewWebSocketHandler(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := router.New()
	h.RegisterRoutes(r, am.APIMiddleware())
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	h.StartHeartbeat()
	srv := &fasthttp.Server{Handler: r.Handler}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		h.Stop()
		_ = srv.Shutdown()
	}()
	addr := ln.Addr().String()

	dial := func(origin string) (int, error) {
		header := http.Header{}
		header.Set("Origin", origin)
		header.Set("Cookie", "token=admin-session")
		conn, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/ws", header)
		status := 0
		if resp != nil {
			status = resp.StatusCode
			_ = resp.Body.Close()
		}
		if conn != nil {
			_ = conn.Close()
		}
		return status, err
	}

	t.Run("own origin upgrades", func(t *testing.T) {
		status, err := dial("http://" + addr)
		if err != nil || status != http.StatusSwitchingProtocols {
			t.Fatalf("own-origin upgrade: status %d, err %v; want 101", status, err)
		}
	})
	t.Run("other localhost port is refused", func(t *testing.T) {
		status, err := dial("http://localhost:5173")
		if err == nil || status != http.StatusForbidden {
			t.Fatalf("upgrade from another localhost origin: status %d, err %v; want a refused handshake with 403", status, err)
		}
	})
}

// BenchmarkIsCookieSessionOtherOrigin measures the browser-origin decision for cookie-authenticated
// requests on its common paths: a same-origin dashboard write (Sec-Fetch-Site), a write carrying
// the gateway's own Origin (short and long Host), a write from another origin that is refused, and a safe
// read the decision returns early on. BenchmarkAPIMiddleware_CookieOriginCheck measures a request
// authenticated by a header, which never reaches the decision.
func BenchmarkIsCookieSessionOtherOrigin(b *testing.B) {
	cases := []struct {
		name, method, host, origin, fetchSite string
		want                                  bool
	}{
		{name: "allow_same_origin_fetch_metadata", method: fasthttp.MethodPost, fetchSite: "same-origin"},
		{name: "allow_own_origin", method: fasthttp.MethodPost, origin: "http://bifrost.corp.example:8080"},
		{name: "refuse_other_origin", method: fasthttp.MethodPost, origin: "https://other.example", fetchSite: fetchSiteOtherSite, want: true},
		{name: "allow_own_origin_long_host", method: fasthttp.MethodPost, host: "bifrost-gateway.internal.corp.example.com:8443", origin: "http://bifrost-gateway.internal.corp.example.com:8443"},
		{name: "safe_read_returns_early", method: fasthttp.MethodGet, origin: "https://other.example", fetchSite: fetchSiteOtherSite},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(tc.method)
			ctx.Request.SetRequestURI("/api/mcp/client")
			host := tc.host
			if host == "" {
				host = cookieOriginGatewayHost
			}
			ctx.Request.Header.SetHost(host)
			if tc.origin != "" {
				ctx.Request.Header.Set("Origin", tc.origin)
			}
			if tc.fetchSite != "" {
				ctx.Request.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			b.ReportAllocs()
			for b.Loop() {
				if got := isCookieSessionOtherOrigin(ctx, cookieOriginAllowedOrigins); got != tc.want {
					b.Fatalf("%s: refused = %v, want %v", tc.name, got, tc.want)
				}
			}
		})
	}
}

// TestIsCookieSessionOtherOrigin_AllocatesNothingForLongHosts pins the zero-allocation claim for
// hosts and origins longer than Go's 32-byte stack buffer for string conversions.
func TestIsCookieSessionOtherOrigin_AllocatesNothingForLongHosts(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/api/mcp/client")
	ctx.Request.Header.SetHost("bifrost-gateway.internal.corp.example.com:8443")
	ctx.Request.Header.Set("Origin", "http://bifrost-gateway.internal.corp.example.com:8443")
	if isCookieSessionOtherOrigin(ctx, cookieOriginAllowedOrigins) {
		t.Fatal("own origin with a long host was refused")
	}
	if allocs := testing.AllocsPerRun(100, func() { isCookieSessionOtherOrigin(ctx, cookieOriginAllowedOrigins) }); allocs != 0 {
		t.Fatalf("own-origin decision with a long host allocated %v times per call, want 0", allocs)
	}
}

// BenchmarkAPIMiddleware_CookieOriginCheck runs a state-changing request through APIMiddleware
// two ways: authenticated by a Bearer session header (the origin check is never called) and by
// the session cookie from the gateway's own origin (the check runs and allows it). The gap
// between them is the check's cost on the real path.
func BenchmarkAPIMiddleware_CookieOriginCheck(b *testing.B) {
	SetLogger(&mockLogger{})
	for _, tc := range []struct {
		name   string
		bearer bool
	}{
		{name: "bearer_header_not_checked", bearer: true},
		{name: "cookie_own_origin_checked"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			am := newCookieOriginAuthMiddleware(&cookieOriginSessionStore{})
			handler := am.APIMiddleware()(func(*fasthttp.RequestCtx) {})
			ctx := &fasthttp.RequestCtx{}
			b.ReportAllocs()
			for b.Loop() {
				ctx.Request.Reset()
				ctx.Response.Reset()
				ctx.Request.Header.SetMethod(fasthttp.MethodPost)
				ctx.Request.SetRequestURI("/api/mcp/client")
				ctx.Request.Header.SetHost(cookieOriginGatewayHost)
				ctx.Request.Header.Set("Origin", "http://"+cookieOriginGatewayHost)
				if tc.bearer {
					ctx.Request.Header.Set("Authorization", "Bearer admin-session")
				} else {
					ctx.Request.Header.SetCookie("token", "admin-session")
				}
				handler(ctx)
				if ctx.Response.StatusCode() != fasthttp.StatusOK {
					b.Fatalf("%s: status %d, body %s", tc.name, ctx.Response.StatusCode(), ctx.Response.Body())
				}
			}
		})
	}
}

// TestSetupSessionWebSocket_ViteDevProxyHeaders pins the setup-cookie WebSocket upgrade for the
// two header shapes a Vite dev proxy can deliver. Browsers send no Sec-Fetch-Site on upgrades, so
// the upgrade passes only when the proxy keeps the page's Host (changeOrigin: false) and Origin
// matches it; a proxy that rewrites Host to the gateway's port leaves a foreign-looking Origin
// and is refused. viteDevProxy.test.ts checks the dev proxy keeps the Host.
func TestSetupSessionWebSocket_ViteDevProxyHeaders(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tc := range []struct {
		name, host string
		want       bool
	}{
		{name: "Host kept as the page's (changeOrigin false)", host: "localhost:3000", want: true},
		{name: "Host rewritten to the gateway (changeOrigin true)", host: "localhost:8080", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			am := newSetupLockedAuthMiddleware("s3cret", nil)
			cookie, _, err := am.IssueSetupSession(time.Now())
			if err != nil {
				t.Fatal(err)
			}
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodGet)
			ctx.Request.SetRequestURI("/ws?ticket=0123456789abcdef")
			ctx.Request.Header.Set("Upgrade", "websocket")
			ctx.Request.Header.Set("Connection", "Upgrade")
			ctx.Request.Header.SetHost(tc.host)
			ctx.Request.Header.Set("Origin", "http://localhost:3000")
			ctx.Request.Header.SetCookie(SetupSessionCookie, cookie)
			assertCookieOriginDecision(t, ctx, runOSSAPIChain(am, ctx), tc.want)
		})
	}
}

// ticketUpgradeSessionStore answers GetSession for "ticket-session" only, so a request that
// reaches the handler on the "admin-session" cookie instead would be visible. The embedded
// interface makes any other store access fail loudly.
type ticketUpgradeSessionStore struct {
	configstore.ConfigStore
}

// GetSession returns a live session for "ticket-session" and "admin-session", nothing otherwise.
func (s *ticketUpgradeSessionStore) GetSession(_ context.Context, token string) (*tables.SessionsTable, error) {
	if token == "ticket-session" || token == "admin-session" {
		return &tables.SessionsTable{Token: token, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	return nil, nil
}

// TestAuthMiddleware_WebSocketTicketUpgrade_OtherOriginWithIncidentalCookie pins the dashboard
// WebSocket's ticket path. A ticket (hex from the in-memory store, base64url.base64url from the
// signed store a configured encryption key selects) is its own credential: an Origin from another site
// and an incidental session cookie do not change the decision, the session the ticket names is
// the one bound to the request, and a ticket that does not validate answers 401 without falling
// back to the cookie.
func TestAuthMiddleware_WebSocketTicketUpgrade_OtherOriginWithIncidentalCookie(t *testing.T) {
	SetLogger(&mockLogger{})
	newStore := func(t *testing.T, signed bool) *WSTicketStore {
		t.Helper()
		live, err := livestore.New()
		if err != nil {
			t.Fatalf("live store: %v", err)
		}
		t.Cleanup(live.Close)
		var store *WSTicketStore
		if signed {
			store, err = NewSignedWSTicketStore(live, []byte("0123456789abcdef0123456789abcdef"))
		} else {
			store, err = NewWSTicketStore(live)
		}
		if err != nil {
			t.Fatalf("ticket store: %v", err)
		}
		return store
	}
	for _, tc := range []struct {
		name        string
		signed      bool
		badTicket   bool
		upgrade     string
		wantReached bool
		wantStatus  int
	}{
		{name: "in-memory ticket", wantReached: true},
		{name: "signed ticket", signed: true, wantReached: true},
		{name: "in-memory ticket with list-form Upgrade", upgrade: "websocket, foo", wantReached: true},
		{name: "signed ticket with mixed-case Upgrade", signed: true, upgrade: "WebSocket", wantReached: true},
		{name: "in-memory ticket that does not validate", badTicket: true, wantStatus: fasthttp.StatusUnauthorized},
		{name: "signed ticket that does not validate", signed: true, badTicket: true, wantStatus: fasthttp.StatusUnauthorized},
		{name: "in-memory ticket that does not validate, list-form Upgrade", badTicket: true, upgrade: "websocket, foo", wantStatus: fasthttp.StatusUnauthorized},
		{name: "signed ticket that does not validate, mixed-case Upgrade", signed: true, badTicket: true, upgrade: "WebSocket", wantStatus: fasthttp.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tickets := newStore(t, tc.signed)
			ticket, err := tickets.Issue("ticket-session")
			if err != nil {
				t.Fatalf("Issue: %v", err)
			}
			if tc.signed != strings.Contains(ticket, ".") {
				t.Fatalf("ticket %q has the wrong format for signed=%v", ticket, tc.signed)
			}
			if tc.badTicket {
				ticket += "x"
			}
			am := &AuthMiddleware{store: &ticketUpgradeSessionStore{}, wsTicketStore: tickets}
			am.UpdateAuthConfig(&configstore.AuthConfig{
				AdminUserName: schemas.NewSecretVar("admin"),
				AdminPassword: schemas.NewSecretVar("hashedpassword"),
				IsEnabled:     true,
			})
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodGet)
			ctx.Request.SetRequestURI("/ws?ticket=" + ticket)
			ctx.Request.Header.SetHost("localhost:8080")
			ctx.Request.Header.Set("Origin", "https://other.example")
			upgrade := tc.upgrade
			if upgrade == "" {
				upgrade = "websocket"
			}
			ctx.Request.Header.Set("Upgrade", upgrade)
			ctx.Request.Header.Set("Connection", "Upgrade")
			ctx.Request.Header.SetCookie("token", "admin-session")
			reached := false
			am.APIMiddleware()(func(*fasthttp.RequestCtx) { reached = true })(ctx)
			if reached != tc.wantReached {
				t.Fatalf("handler reached = %v, want %v (status %d, body %s)", reached, tc.wantReached, ctx.Response.StatusCode(), ctx.Response.Body())
			}
			if tc.wantReached {
				if got := ctx.UserValue(schemas.BifrostContextKeySessionToken); got != "ticket-session" {
					t.Fatalf("session bound to the request = %v, want the ticket's session", got)
				}
				return
			}
			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status %d, want %d (body %s)", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
			}
		})
	}
}
