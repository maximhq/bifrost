package handlers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	ws "github.com/fasthttp/websocket"
	"github.com/google/uuid"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/temptoken"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/integrations"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"golang.org/x/sync/semaphore"
)

var loggingSkipPaths = []string{"/health", "/_next", "/api/dev/"}
var realtimeTransportPaths = buildRealtimeTransportPathSet()

// apiPathPrefix is the route prefix whose responses must never be served from a shared cache.
const apiPathPrefix = "/api/"

// SecurityHeadersMiddleware sets security-related HTTP headers on every response.
// This should wrap the outermost handler so all responses (API, UI, errors) include these headers.
func SecurityHeadersMiddleware() schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			applySecurityHeaders(ctx)
			next(ctx)
		}
	}
}

// RequireConfigStoreMiddleware answers 503 on a configuration route when the config store is
// disabled (store is nil). Configuration then comes only from config.json and changes only on a
// restart, so every configuration route, reads included, refuses here instead of checking the
// store itself. The store is fixed at boot, so the choice is made once, when the route is
// registered. It goes after the auth middlewares, so an unauthenticated caller is refused before
// it learns whether the store is enabled.
func RequireConfigStoreMiddleware(store configstore.ConfigStore) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		if store != nil {
			return next
		}
		return func(ctx *fasthttp.RequestCtx) {
			SendError(ctx, fasthttp.StatusServiceUnavailable, "config store not available")
		}
	}
}

// applySecurityHeaders sets the security headers. RecoveryMiddleware re-applies
// them after resetting a panicked response.
func applySecurityHeaders(ctx *fasthttp.RequestCtx) {
	ctx.Response.Header.Set("X-Frame-Options", "DENY")
	ctx.Response.Header.Set("X-Content-Type-Options", "nosniff")
	ctx.Response.Header.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	ctx.Response.Header.Set("Content-Security-Policy", "frame-ancestors 'none'")
	ctx.Response.Header.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	// Only set HSTS when serving over HTTPS (direct TLS or a proxy's forwarded-proto header)
	if lib.RequestIsHTTPS(ctx) {
		ctx.Response.Header.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
	// Keep CDNs from caching API responses; handlers may override.
	if strings.HasPrefix(string(ctx.Request.URI().PathOriginal()), apiPathPrefix) {
		ctx.Response.Header.Set("Cache-Control", "no-store")
	}
}

// RecoveryMiddleware recovers from panics anywhere in the wrapped handler chain
// so a single malformed request cannot crash the whole process. fasthttp.Server
// has no built-in panic recovery (unlike net/http's Server, it never wraps the
// handler in a recover()), so any panic reachable from request-derived input -
// a malformed payload tripping an out-of-bounds slice access deep in a
// dependency, for example - is otherwise fatal to every in-flight request.
// It sits inside SecurityHeaders and CORS, and inside Tracing on inference
// routes, so the 500 is written before their deferred observers (access log,
// root span status) read the response status. See ServerRootHandler and
// InferenceOuterMiddlewares.
func RecoveryMiddleware(cors *CorsMiddleware) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			defer func() {
				if r := recover(); r != nil {
					// Never format r with %v: a panic value can wrap request content or secrets.
					logger.Error(fmt.Sprintf("recovered from panic in request handler: %s\n%s", lib.PanicSummary(r), debug.Stack()))
					// Reset drops partial handler output, including the headers the outer
					// SecurityHeaders and CORS middlewares set before the panic, so re-apply them.
					ctx.Response.Reset()
					applySecurityHeaders(ctx)
					if cfg := cors.config.Load(); cfg != nil {
						cors.applyHeaders(ctx, cfg)
					}
					restoreCorrelationHeaders(ctx)
					SendError(ctx, fasthttp.StatusInternalServerError, lib.ClientSafeInternalErrorMessage)
				}
			}()
			next(ctx)
		}
	}
}

// restoreCorrelationHeaders re-sets the x-bifrost-request-id, x-request-id and
// x-bifrost-trace-id response headers TracingMiddleware set, after RecoveryMiddleware
// resets a panicked response.
// It reads them back from the request header and user value Tracing wrote, so nothing
// is saved up front on the normal path. It is a no-op when Tracing did not run.
func restoreCorrelationHeaders(ctx *fasthttp.RequestCtx) {
	exportTraceID, ok := ctx.UserValue(schemas.BifrostContextKeyExportTraceID).(string)
	if !ok || exportTraceID == "" {
		return
	}
	requestID := ctx.Request.Header.Peek("x-request-id")
	ctx.Response.Header.SetBytesV(lib.HeaderBifrostRequestID, requestID)
	ctx.Response.Header.SetBytesV(lib.HeaderRequestID, requestID)
	ctx.Response.Header.Set(lib.HeaderBifrostTraceID, exportTraceID)
}

// recoverWebSocketSession is deferred first inside every WebSocket upgrade callback.
// A hijacked connection is served on its own goroutine after the HTTP handler, and
// therefore after RecoveryMiddleware, has returned, so a panic there would otherwise
// end the whole process. The panic is logged the same way and only this connection is
// dropped (the callback's own deferred conn.Close runs after this recover).
func recoverWebSocketSession(conn *ws.Conn) {
	if r := recover(); r != nil {
		logWebSocketPanic(conn, r)
	}
}

// runWebSocketRelay runs one relay of a WebSocket session on the current goroutine and turns a
// panic inside it into the error it returns, logged like recoverWebSocketSession. The relays
// of a session run on their own goroutines, past the recover deferred by the upgrade callback,
// so without this a panic in a plugin hook on the relay path would end the process rather
// than the session. The error carries the panic summary only, never the panic value.
func runWebSocketRelay(conn *ws.Conn, relay func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			logWebSocketPanic(conn, r)
			err = fmt.Errorf("websocket relay panicked: %T", r)
		}
	}()
	return relay()
}

// logWebSocketPanic logs a recovered panic of a WebSocket session with the peer address and
// the panic value's type only. Plugin hooks run on these paths, and a runtime.Error they raise
// may carry whatever they put in its text, so unlike the request path the text is never kept.
func logWebSocketPanic(conn *ws.Conn, r any) {
	logger.Error(fmt.Sprintf("recovered from panic in websocket session (%s): %T\n%s", webSocketPeer(conn), r, debug.Stack()))
}

// webSocketPeer is the peer address of a connection, or empty when there is none to read: a
// hijacked connection fasthttp has already recycled has no net.Conn underneath, and asking it
// would panic inside the panic report.
func webSocketPeer(conn *ws.Conn) (remote string) {
	defer func() {
		if recover() != nil {
			remote = ""
		}
	}()
	if conn == nil || conn.RemoteAddr() == nil {
		return ""
	}
	return conn.RemoteAddr().String()
}

// ServerRootHandler wraps the router with the server-level middlewares. The
// base-path middleware is added outermost only when server.base_path is
// configured, so the default chain is unchanged.
func ServerRootHandler(cors *CorsMiddleware, config *lib.Config, router fasthttp.RequestHandler) fasthttp.RequestHandler {
	return RequestBodyMiddleware(config)(BasePathRootHandler(config, SecurityHeadersMiddleware()(cors.Middleware()(RecoveryMiddleware(cors)(RequestDecompressionMiddleware(config)(router))))))
}

// drainRequestBodyStream discards what the handler left unread of a streamed request body, so the
// connection can serve another request. The stream ends at the request's Content-Length, so this
// reads at most that much, through io.Discard's pooled buffer; a fully read body costs one read
// that returns EOF. It reports false when the body could not be drained, including a stream that
// something else already released, since what that left unread is unknown.
func drainRequestBodyStream(ctx *fasthttp.RequestCtx) bool {
	stream := ctx.RequestBodyStream()
	if stream == nil {
		return false
	}
	_, err := io.Copy(io.Discard, stream)
	return err == nil
}

// streamedRequestBodyPool reuses buffers when RequestBodyMiddleware materializes
// known-length streamed request bodies instead of calling Request.Body() directly.
var streamedRequestBodyPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

// initialStreamedBodyReserve bounds the upfront bytes.Buffer.Grow reservation
// before reading a known-length streamed request body. fasthttp dispatches
// streamed handlers after pre-reading at most 8 KiB, so capping the initial
// reservation prevents a client declaring a huge Content-Length and stalling
// from forcing a multi-megabyte allocation before bytes arrive; larger bodies
// grow incrementally as BodyWriteTo reads chunks from the stream.
const initialStreamedBodyReserve = 8 << 10

// releaseStreamedBodyBuffer resets and returns buf to streamedRequestBodyPool unless
// its capacity exceeds poolLimit.
func releaseStreamedBodyBuffer(buf *bytes.Buffer, poolLimit int) {
	if poolLimit != lib.BodyBufferPoolLimitDisabled && buf.Cap() > poolLimit {
		return
	}
	buf.Reset()
	streamedRequestBodyPool.Put(buf)
}

// RequestBodyMiddleware enforces the request body limit and decides which bodies stay streamed
// when the server streams request bodies (fasthttp StreamRequestBody, which the gateway turns on
// so multipart uploads are not buffered). On a server that does not stream it does nothing.
//
// Only a plain multipart upload of known length stays a stream: the handler parses it from the
// connection with an 8 KB in-memory limit, so files go straight to temp files. fasthttp's own
// parse while reading the request buffered the first 16 MB of every file (~64 MB allocated per
// upload) before spilling. Every other body is read here into the request's pooled buffer, which
// leaves the request exactly as a buffering server would: no body stream, Body() in memory. Code
// that reads a body stream as a large payload (GenAI request-type detection, streaming
// decompression) therefore sees no change.
//
// A streaming server does not reject a body over MaxRequestBodySize (it streams it instead), so
// the limit is enforced here with the same 413 the server's error handler sends: from
// Content-Length, or while reading a chunked body.
//
// A streaming server also does not drain a body the handler left unread: the rest of it stays on
// the keep-alive connection and is parsed as the next request. An upload answered before its form
// is read (an auth failure, a rate limit) is therefore drained here after the handler, at most its
// Content-Length, which is within the limit: a buffering server read it all before the handler, so
// the client still gets the response and keeps the connection. A refused oversized body is not
// drained; the response closes the connection, as the buffering server's 413 did.
func RequestBodyMiddleware(config *lib.Config) schemas.BifrostHTTPMiddleware {
	limit := requestBodyCap(config)
	var serverCfg *lib.ServerConfig
	if config != nil {
		serverCfg = config.ServerConfig
	}
	poolLimit := lib.ResolveBodyBufferPoolLimit(serverCfg, limit)
	tooLarge := lib.RequestErrorHandler(limit>>20, func(format string, args ...any) {
		if logger != nil {
			logger.Warn(format, args...)
		}
	})
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			if !ctx.Request.IsBodyStream() {
				next(ctx)
				return
			}
			contentLength := ctx.Request.Header.ContentLength()
			if contentLength > limit {
				tooLarge(ctx, fasthttp.ErrBodyTooLarge)
				ctx.SetConnectionClose()
				return
			}
			if contentLength >= 0 && len(ctx.Request.Header.MultipartFormBoundary()) > 0 && len(ctx.Request.Header.ContentEncoding()) == 0 {
				next(ctx)
				if !drainRequestBodyStream(ctx) {
					ctx.SetConnectionClose()
				}
				return
			}
			if contentLength < 0 {
				// Chunked: read at most one byte past the limit, so an oversized body is
				// refused without being held.
				body, err := io.ReadAll(io.LimitReader(ctx.RequestBodyStream(), int64(limit)+1))
				if err != nil {
					SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("failed to read request body: %v", err))
					ctx.SetConnectionClose()
					return
				}
				if len(body) > limit {
					tooLarge(ctx, fasthttp.ErrBodyTooLarge)
					ctx.SetConnectionClose()
					return
				}
				ctx.Request.SetBodyRaw(body)
			} else {
				// Materialize via BodyWriteTo into a pooled buffer instead of calling Request.Body()
				// on an active stream (which logs a fasthttp warning and masks read errors), then
				// hand ownership of the buffer slice to ctx.Request so handlers/streams may retain
				// Request.Body() slices after next(ctx) returns.
				buf := streamedRequestBodyPool.Get().(*bytes.Buffer)
				buf.Reset()
				buf.Grow(min(contentLength, initialStreamedBodyReserve))
				if err := ctx.Request.BodyWriteTo(buf); err != nil {
					releaseStreamedBodyBuffer(buf, poolLimit)
					SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("failed to read request body: %v", err))
					ctx.SetConnectionClose()
					return
				}
				if buf.Len() != contentLength {
					releaseStreamedBodyBuffer(buf, poolLimit)
					SendError(ctx, fasthttp.StatusBadRequest, "failed to read request body: incomplete body")
					ctx.SetConnectionClose()
					return
				}
				body := buf.Bytes()
				if body == nil {
					body = []byte{}
				}
				old := ctx.Request.SwapBody(body)
				*buf = *bytes.NewBuffer(old[:0])
				releaseStreamedBodyBuffer(buf, poolLimit)
			}
			next(ctx)
		}
	}
}

// BasePathRootHandler wraps a server's root handler with the base-path strip
// when server.base_path is configured, and returns next unchanged otherwise.
// ServerRootHandler applies it; a build that assembles its own root chain
// instead of calling ServerRootHandler wraps that chain with it, once and
// outermost. Wrapping a chain that already went through ServerRootHandler
// would strip the prefix twice.
func BasePathRootHandler(config *lib.Config, next fasthttp.RequestHandler) fasthttp.RequestHandler {
	if config == nil || config.ServerConfig == nil || config.ServerConfig.BasePath == "" {
		return next
	}
	return basePathMiddleware(config.ServerConfig.BasePath)(next)
}

// basePathMiddleware strips basePath (normalized, e.g. "/bifrost") from the
// request URI so every route, auth whitelist entry and path check downstream
// sees the root-relative path. Requests that do not carry the prefix pass
// through untouched, so proxies that already strip it, and unprefixed probes
// such as /health, keep working. The match is on whole segments: "/bifrostx"
// is not stripped. It is unexported so ServerRootHandler stays the only place
// it is wired; a second wiring would strip the prefix twice.
//
// A same-origin Location on the response to a prefixed request gets the prefix
// back (see prefixLocation): the router builds its trailing-slash and
// fixed-path redirects from the stripped path, which would otherwise send the
// browser out from under the proxy prefix.
func basePathMiddleware(basePath string) schemas.BifrostHTTPMiddleware {
	prefix := []byte(basePath)
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			if !stripBasePath(ctx, prefix) {
				next(ctx)
				return
			}
			next(ctx)
			prefixLocation(ctx, prefix)
		}
	}
}

// stripBasePath rewrites the raw request URI without the prefix and reports
// whether it did. The URI is re-set, not just the path, so Path() and
// PathOriginal() agree afterwards.
func stripBasePath(ctx *fasthttp.RequestCtx, prefix []byte) bool {
	uri := ctx.Request.URI()
	rawPath := uri.PathOriginal()
	if !bytes.HasPrefix(rawPath, prefix) {
		return false
	}
	rest := rawPath[len(prefix):]
	if len(rest) > 0 && rest[0] != '/' {
		return false
	}
	var stack [512]byte
	buf := stack[:0]
	if len(rest) == 0 {
		buf = append(buf, '/')
	} else {
		buf = append(buf, rest...)
	}
	if query := uri.QueryString(); len(query) > 0 {
		buf = append(buf, '?')
		buf = append(buf, query...)
	}
	ctx.Request.SetRequestURIBytes(buf)
	return true
}

// prefixLocation puts prefix in front of the path of the response's Location
// header when it points at this origin (a root-relative path, or an absolute
// URL whose host is the request's Host) and is not already under prefix.
// Protocol-relative and other-origin URLs are left alone, as is a Location the
// handler marked with markLocationExternal.
func prefixLocation(ctx *fasthttp.RequestCtx, prefix []byte) {
	loc := ctx.Response.Header.Peek(fasthttp.HeaderLocation)
	if len(loc) == 0 {
		return
	}
	if external, _ := ctx.UserValue(locationExternalKey).(bool); external {
		return
	}
	var pathStart int
	if loc[0] == '/' {
		if len(loc) > 1 && (loc[1] == '/' || loc[1] == '\\') {
			return
		}
	} else {
		sep := bytes.Index(loc, []byte("://"))
		if sep <= 0 {
			return
		}
		authorityStart := sep + len("://")
		authority := loc[authorityStart:]
		if end := bytes.IndexAny(authority, "/?#"); end >= 0 {
			authority = authority[:end]
		}
		if !bytes.EqualFold(authority, ctx.Host()) {
			return
		}
		pathStart = authorityStart + len(authority)
	}
	path := loc[pathStart:]
	if bytes.HasPrefix(path, prefix) && (len(path) == len(prefix) || bytes.IndexByte([]byte("/?#"), path[len(prefix)]) >= 0) {
		return
	}
	out := make([]byte, 0, len(loc)+len(prefix))
	out = append(out, loc[:pathStart]...)
	out = append(out, prefix...)
	out = append(out, path...)
	ctx.Response.Header.SetBytesV(fasthttp.HeaderLocation, out)
}

// InferenceOuterMiddlewares returns the middlewares that wrap every inference route
// chain. Recovery sits directly inside Tracing so a panic anywhere in the chain is
// turned into a 500 before the tracing defer records the root span status.
func InferenceOuterMiddlewares(tm *TracingMiddleware, cors *CorsMiddleware) []schemas.BifrostHTTPMiddleware {
	return []schemas.BifrostHTTPMiddleware{tm.Middleware(), RecoveryMiddleware(cors)}
}

// corsMiddlewareConfig is an immutable snapshot of the CORS-relevant client settings,
// rebuilt by UpdateConfig when they are reloaded. The slices are cloned at construction,
// so the snapshot never aliases the shared record.
type corsMiddlewareConfig struct {
	dumpErrorsInConsoleLogs bool
	allowedOrigins          []string
	allowedHeaders          []string
	allowHeaders            string // Access-Control-Allow-Headers when nothing is reflected, joined once
}

// defaultCorsAllowedHeaders are allowed on every route. SetupTokenHeader is sent by the dashboard
// on every call while the OSS setup lock is active, so a UI served from another origin must be able
// to preflight it. The MCP Streamable HTTP headers ride on every request a browser MCP client makes
// after initialize, and on every 2026-07-28 request.
var defaultCorsAllowedHeaders = []string{"Content-Type", "Authorization", "X-Requested-With", "X-Stainless-Timeout", "X-Api-Key", "X-OpenAI-Agents-SDK", "X-Operation-ID", "X-Bifrost-View-As", SetupTokenHeader,
	"MCP-Protocol-Version", "Mcp-Session-Id", "Mcp-Method", "Mcp-Name", "Last-Event-ID"}

// corsAllowHeaders joins the default headers with the configured extras, skipping duplicates.
func corsAllowHeaders(configured []string) string {
	headers := slices.Clone(defaultCorsAllowedHeaders)
	for _, header := range configured {
		if header != "*" && !slices.Contains(headers, header) {
			headers = append(headers, header)
		}
	}
	return strings.Join(headers, ", ")
}

// newCorsMiddlewareConfig builds an immutable snapshot from the client settings,
// cloning the slices so the snapshot never aliases the shared record.
func newCorsMiddlewareConfig(config *lib.Config) *corsMiddlewareConfig {
	if config == nil {
		return nil
	}
	cc := config.ClientSettings()
	return &corsMiddlewareConfig{
		dumpErrorsInConsoleLogs: cc.DumpErrorsInConsoleLogs,
		allowedOrigins:          slices.Clone(cc.AllowedOrigins),
		allowedHeaders:          slices.Clone(cc.AllowedHeaders),
		allowHeaders:            corsAllowHeaders(cc.AllowedHeaders),
	}
}

// CorsMiddleware handles CORS headers for localhost and configured allowed origins.
// The snapshot is held in an atomic.Pointer so UpdateConfig can swap it at runtime
// without racing in-flight requests, which read the pointer concurrently. Because the
// snapshot is immutable (slices cloned), readers never observe a torn or half-updated
// config even while a reload swaps in a new one.
type CorsMiddleware struct {
	config atomic.Pointer[corsMiddlewareConfig]
}

func NewCorsMiddleware(config *lib.Config) *CorsMiddleware {
	c := &CorsMiddleware{}
	c.config.Store(newCorsMiddlewareConfig(config))
	return c
}

// UpdateConfig atomically swaps in a fresh immutable snapshot of the configuration.
// In-flight requests reading the pointer observe either the old or the new snapshot,
// never a torn value. ReloadClientConfigFromConfigStore must call this whenever the
// client config is refreshed, mirroring how AuthMiddleware is updated.
func (c *CorsMiddleware) UpdateConfig(config *lib.Config) {
	c.config.Store(newCorsMiddlewareConfig(config))
}

// logRequestTarget is the request target for the access log with api-key and key query values redacted: the
// Azure Voice Live JavaScript SDK always sends its key, a virtual key here, as api-key, and a Gemini Live
// client may send its own as key. The parsed names are checked, so a percent-encoded name is redacted too.
func logRequestTarget(ctx *fasthttp.RequestCtx) string {
	uri := ctx.RequestURI()
	q := bytes.IndexByte(uri, '?')
	if q < 0 {
		return string(uri)
	}
	// Both secret names contain "key"; any other query is parsed only when it percent-encodes
	// something, which can spell a secret name.
	raw := uri[q+1:]
	if !bytes.Contains(raw, []byte("key")) && bytes.IndexByte(raw, '%') < 0 {
		return string(uri)
	}
	// The target logged is the one the client sent, so redaction reads that query, not the
	// parsed query args, from which a pre hook may have deleted the credential.
	sent := fasthttp.AcquireArgs()
	defer fasthttp.ReleaseArgs(sent)
	sent.ParseBytes(raw)
	if !sent.Has("api-key") && !sent.Has("key") {
		return string(uri)
	}
	// Args.Set would replace only the first of a repeated name, so every pair is rebuilt.
	var args fasthttp.Args
	for name, value := range sent.All() {
		if string(name) == "api-key" || string(name) == "key" {
			args.AddBytesK(name, schemas.RedactedAttrValue)
			continue
		}
		args.AddBytesKV(name, value)
	}
	return string(ctx.Request.URI().PathOriginal()) + "?" + args.String()
}

// CorsMiddleware handles CORS headers for localhost and configured allowed origins
func (c *CorsMiddleware) Middleware() schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			// Snapshot the config once per request so a concurrent UpdateConfig swap
			// cannot apply two different configs within a single response.
			cfg := c.config.Load()
			if cfg == nil {
				SendError(ctx, fasthttp.StatusInternalServerError, "CORS middleware configuration not loaded")
				return
			}
			shouldLog := slices.IndexFunc(loggingSkipPaths, func(path string) bool {
				return strings.HasPrefix(string(ctx.RequestURI()), path)
			}) == -1
			if shouldLog {
				startTime := time.Now()
				defer func() {
					statusCode := ctx.Response.Header.StatusCode()
					level := schemas.LogLevelInfo
					if statusCode >= 500 {
						level = schemas.LogLevelError
					} else if statusCode >= 400 {
						level = schemas.LogLevelWarn
					}
					logBuilder := logger.LogHTTPRequest(level, "request completed").
						Str("http.method", string(ctx.Method())).
						Str("http.target", logRequestTarget(ctx)).
						Int("http.status_code", statusCode).
						Int64("http.request_duration_ms", time.Since(startTime).Milliseconds()).
						Str("http.remote_addr", ctx.RemoteAddr().String()).
						Str("http.user_agent", string(ctx.Request.Header.UserAgent()))
					if forwarded := lib.ClientForwardedIP(ctx); forwarded != "" {
						logBuilder = logBuilder.Str("http.forwarded_for", forwarded)
					}
					if traceID, ok := ctx.UserValue(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
						logBuilder = logBuilder.Str("trace_id", traceID)
					}
					// Emit the request ID alongside trace_id
					if requestID := string(ctx.Request.Header.Peek("x-request-id")); requestID != "" {
						logBuilder = logBuilder.Str("request_id", requestID)
					}
					if cfg.dumpErrorsInConsoleLogs {
						if statusCode >= 400 && !ctx.Response.IsBodyStream() {
							if body := ctx.Response.Body(); len(body) > 0 {
								logBuilder = logBuilder.Str("http.error", string(body))
							}
						}
					}
					logBuilder.Send()
				}()
			}
			allowed := c.applyHeaders(ctx, cfg)
			// Handle preflight OPTIONS requests
			if string(ctx.Method()) == "OPTIONS" {
				if allowed {
					ctx.SetStatusCode(fasthttp.StatusOK)
				} else {
					ctx.SetStatusCode(fasthttp.StatusForbidden)
				}
				return
			}
			next(ctx)
		}
	}
}

// applyHeaders sets the CORS response headers for the request origin and reports
// whether the origin is allowed. RecoveryMiddleware re-applies them after
// resetting a panicked response.
func (c *CorsMiddleware) applyHeaders(ctx *fasthttp.RequestCtx, cfg *corsMiddlewareConfig) bool {
	origin := string(ctx.Request.Header.Peek("Origin"))
	allowed := IsOriginAllowed(origin, cfg.allowedOrigins)
	// Credentialed responses are sent when the origin is not matched solely by a
	// wildcard AllowedOrigins — i.e. the origin is localhost or explicitly listed.
	credentialed := !slices.Contains(cfg.allowedOrigins, "*") ||
		isLocalhostOrigin(origin) ||
		slices.Contains(cfg.allowedOrigins, origin)

	// Check if origin is allowed (localhost always allowed + configured origins)
	if allowed {
		// Built only for an allowed origin: a refused one gets no CORS headers, so it costs nothing.
		allowHeaders := cfg.allowHeaders
		requested := ctx.Request.Header.Peek("Access-Control-Request-Headers")
		if slices.Contains(cfg.allowedHeaders, "*") {
			if credentialed {
				// Per the Fetch spec, Access-Control-Allow-Headers: * is NOT treated as a
				// wildcard when Access-Control-Allow-Credentials: true is set — browsers
				// interpret it as a literal header name. For credentialed preflight requests,
				// reflect back the requested headers instead.
				if len(requested) > 0 {
					allowHeaders = string(requested)
				}
				// For non-preflight requests (no Access-Control-Request-Headers), keep defaults.
			} else {
				// "*" never covers Authorization (Fetch standard), so it stays listed explicitly.
				allowHeaders = cfg.allowHeaders + ", *"
			}
		} else if len(requested) > 0 {
			// Mcp-Param-* names come from each tool's x-mcp-header annotations, so they are echoed from the preflight.
			allowHeaders = appendMCPParamHeaders(allowHeaders, requested)
		}
		ctx.Response.Header.Set("Access-Control-Allow-Origin", origin)
		ctx.Response.Header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, PATCH, OPTIONS, HEAD")
		ctx.Response.Header.Set("Access-Control-Allow-Headers", allowHeaders)
		if credentialed {
			ctx.Response.Header.Set("Access-Control-Allow-Credentials", "true")
		}
		ctx.Response.Header.Set("Access-Control-Max-Age", "86400")
		// Lets browser clients read the x-bifrost-* headers, which carry extra_fields in headers mode.
		ctx.Response.Header.Set("Access-Control-Expose-Headers", lib.ExposedResponseHeaders)
		// Vary: Origin tells caches that the response varies based on the Origin
		// request header, preventing incorrect CORS headers from being served.
		ctx.Response.Header.Set("Vary", "Origin")
	}
	return allowed
}

const (
	// requestDecompressionMaxRatio bounds how far a compressed request body may expand relative
	// to the bytes received. Real JSON compresses a few times to a few tens of times; only a bomb
	// does better than this.
	requestDecompressionMaxRatio = 100
	// requestDecompressionFloor is the expansion every body is allowed whatever its size, so a
	// small, well-compressed request is never refused for compressing well.
	requestDecompressionFloor = 1 << 20
	// requestDecompressionBudgetFactor sizes the process-wide budget of decompressed bytes in
	// flight, as a multiple of the request body cap. Bodies are charged what they inflate to.
	requestDecompressionBudgetFactor = 4
)

// requestBodyCap is the configured request body cap in bytes, 100 MiB when unset.
func requestBodyCap(config *lib.Config) int {
	if config != nil && config.ClientSettings().MaxRequestBodySizeMB > 0 {
		return config.ClientSettings().MaxRequestBodySizeMB * 1024 * 1024
	}
	return 100 * 1024 * 1024
}

// decompressionAllowance is what a compressed body of compressedLen bytes may expand to: at
// most requestDecompressionMaxRatio times its size, never below the floor, never above the cap.
// A negative length (a chunked body, whose size is unknown) is allowed the cap.
func decompressionAllowance(compressedLen, maxRequestBodyBytes int) int {
	if compressedLen < 0 {
		return maxRequestBodyBytes
	}
	// Compared before multiplying: a length past this would overflow int and wrap below the floor.
	if compressedLen > maxRequestBodyBytes/requestDecompressionMaxRatio {
		return maxRequestBodyBytes
	}
	allowed := compressedLen * requestDecompressionMaxRatio
	if allowed < requestDecompressionFloor {
		allowed = requestDecompressionFloor
	}
	if allowed > maxRequestBodyBytes {
		allowed = maxRequestBodyBytes
	}
	return allowed
}

// RequestDecompressionMiddleware transparently decompresses compressed request bodies.
// Two paths based on compressed Content-Length:
//   - Large or chunked (CL > threshold or CL unknown): streaming decompression via
//     SetBodyStream, avoiding full body materialization. Uses pooled gzip readers
//     matching the response-side pattern in core/providers/utils.
//   - Small (CL ≤ threshold): buffered decompression via io.ReadAll + SetBodyRaw,
//     with decompression bomb protection via MaxRequestBodySizeMB.
//
// This middleware wraps the router, so it runs before route matching and before every auth
// middleware, for anyone who can reach the listener. The work it does must therefore stay in
// proportion to what the caller sent: the cap alone is the wire cap too, and lets a few hundred
// bytes become a 100 MiB buffer. Two bounds keep it proportional. Each body may expand only to
// its decompressionAllowance, and each buffered decompression charges the bytes it actually
// inflates to a process-wide budget, as they are produced, for the life of the request, so
// buffers cannot stack up without bound; a request that cannot be charged is answered 503 at
// once. The allowance is not reserved up front: past cap/requestDecompressionMaxRatio
// compressed it is the whole cap, and booking that for every multi-MB SDK body would refuse
// the fifth concurrent one while the process holds a fraction of the budget. Streaming bodies
// are not buffered here and take no charge.
func RequestDecompressionMiddleware(config *lib.Config) schemas.BifrostHTTPMiddleware {
	budget := semaphore.NewWeighted(int64(requestDecompressionBudgetFactor) * int64(requestBodyCap(config)))
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			if len(ctx.Request.Header.ContentEncoding()) == 0 {
				next(ctx)
				return
			}

			// The decompressed-output cap applies on both paths: the LimitedReader
			// bounds what any codec may expand to, and the zstd decoder itself refuses
			// frames whose declared window or content size exceeds its bounds before
			// allocating them (providerUtils.ZstdDecoderMaxWindow).
			maxRequestBodyBytes := requestBodyCap(config)
			allowed := decompressionAllowance(ctx.Request.Header.ContentLength(), maxRequestBodyBytes)
			refuseExpansion := func(compressedLen int) {
				if allowed >= maxRequestBodyBytes {
					SendError(ctx, fasthttp.StatusRequestEntityTooLarge, fmt.Sprintf("decompressed request body exceeds max allowed size of %d bytes", maxRequestBodyBytes))
					return
				}
				SendError(ctx, fasthttp.StatusRequestEntityTooLarge, fmt.Sprintf("decompressed request body exceeds the expansion allowed for a %d-byte compressed body: at most %d bytes (%dx its size, never below %d bytes or above %d bytes)", compressedLen, allowed, requestDecompressionMaxRatio, requestDecompressionFloor, maxRequestBodyBytes))
			}

			if shouldStreamDecompress(config, ctx) {
				cleanup, applied, err := streamingDecompress(ctx, allowed, maxRequestBodyBytes)
				if errors.Is(err, errCompressedBodyTooLarge) {
					// Refused from its length without being read: close the connection so the
					// unread body is not parsed as the next request.
					ctx.SetConnectionClose()
					SendError(ctx, fasthttp.StatusRequestEntityTooLarge, fmt.Sprintf("compressed request body exceeds max allowed size of %d bytes", maxRequestBodyBytes))
					return
				}
				if providerUtils.IsDecompressionSizeLimitError(err) {
					SendError(ctx, fasthttp.StatusRequestEntityTooLarge, fmt.Sprintf("compressed request body declares a size beyond the max allowed %d bytes: %v", maxRequestBodyBytes, err))
					return
				}
				if err != nil {
					SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid compressed request body: %v", err))
					return
				}
				if applied {
					// Deferred so the pooled decompressor is released even if the
					// handler chain panics and RecoveryMiddleware recovers it.
					defer cleanup()
					next(ctx)
					return
				}
				// No body stream available (StreamRequestBody not enabled) — fall
				// through to the buffered decompression path below.
			}

			// Buffered path: small compressed request — materialize fully. The body is in hand
			// now, so the allowance follows its real length rather than the declared one.
			allowed = decompressionAllowance(len(ctx.Request.Body()), maxRequestBodyBytes)
			body, charged, err := decodeRequestBodyWithLimit(&ctx.Request, allowed, budget)
			defer budget.Release(charged)
			if errors.Is(err, errDecompressionBudgetExhausted) {
				SendError(ctx, fasthttp.StatusServiceUnavailable, "too many compressed request bodies are being decompressed at once; retry shortly or send the body uncompressed")
				return
			}
			if errors.Is(err, errRequestBodyTooLarge) {
				refuseExpansion(len(ctx.Request.Body()))
				return
			}
			if providerUtils.IsDecompressionSizeLimitError(err) {
				SendError(ctx, fasthttp.StatusRequestEntityTooLarge, fmt.Sprintf("compressed request body declares a size beyond the max allowed %d bytes: %v", maxRequestBodyBytes, err))
				return
			}
			if err != nil {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid compressed request body: %v", err))
				return
			}

			ctx.Request.SetBodyRaw(body)
			ctx.Request.Header.Del(fasthttp.HeaderContentEncoding)
			ctx.Request.Header.Del(fasthttp.HeaderContentLength)
			next(ctx)
		}
	}
}

// shouldStreamDecompress returns true when the compressed request body should
// use streaming decompression rather than full materialization. Uses the
// threshold config.StreamingDecompressThreshold answers for this request, or
// DefaultLargePayloadRequestThresholdBytes without one.
// Chunked requests (unknown size) always stream to be safe.
func shouldStreamDecompress(config *lib.Config, ctx *fasthttp.RequestCtx) bool {
	contentLength := ctx.Request.Header.ContentLength()
	// Chunked transfer encoding: fasthttp reports -1. Size unknown, stream to be safe.
	if contentLength < 0 {
		return true
	}
	var threshold int64 = schemas.DefaultLargePayloadRequestThresholdBytes
	if config != nil && config.StreamingDecompressThreshold != nil {
		if custom := config.StreamingDecompressThreshold(); custom > 0 {
			threshold = custom
		}
	}
	return int64(contentLength) > threshold
}

// streamingDecompress replaces the request body with a streaming decompression reader, so a
// large compressed request is never held in memory decompressed. The decompressed stream is
// capped at maxRequestBodyBytes: once a handler has read past the cap the stream fails with
// errRequestBodyTooLarge, so a decompression bomb cannot expand beyond the configured limit.
//
// The compressed bytes are read into memory first, up to maxCompressedBytes. The reader cannot
// wrap the request's own body stream: under StreamRequestBody that stream is fasthttp's
// connection reader, and SetBodyStream releases it, so the next read panicked with
// "BUG: reading released body stream". Holding the compressed body is what the buffered path
// costs too; only the decompressed body is streamed.
//
// Returns (cleanup, applied, err):
//   - applied=true: the body stream was replaced; caller must invoke cleanup after the
//     handler chain completes and the body is fully consumed.
//   - applied=false: no body stream available (StreamRequestBody not enabled on the
//     server). Caller should fall back to the buffered decompression path.
//   - err wraps errCompressedBodyTooLarge when the compressed body is over maxCompressedBytes.
func streamingDecompress(ctx *fasthttp.RequestCtx, maxRequestBodyBytes, maxCompressedBytes int) (cleanup func(), applied bool, err error) {
	bodyStream := ctx.RequestBodyStream()
	if bodyStream == nil {
		return func() {}, false, nil
	}

	compressed, err := readCompressedBody(bodyStream, ctx.Request.Header.ContentLength(), maxCompressedBytes)
	if err != nil {
		return nil, false, err
	}

	encoding := strings.ToLower(strings.TrimSpace(
		string(ctx.Request.Header.ContentEncoding()),
	))

	decompReader, cleanup, err := newDecompressReader(compressed, encoding)
	if err != nil {
		return nil, false, err
	}

	ctx.Request.SetBodyStream(newLimitedBodyReader(decompReader, maxRequestBodyBytes), -1)
	ctx.Request.Header.Del(fasthttp.HeaderContentEncoding)
	ctx.Request.Header.Del(fasthttp.HeaderContentLength)

	return cleanup, true, nil
}

var errCompressedBodyTooLarge = errors.New("compressed request body exceeds max allowed size")

// compressedBodyChunkSize is the size of the pooled chunks a known-length compressed body is read
// into, and so the most memory a client that declares a large body but sends little can pin.
const compressedBodyChunkSize = 1 << 20

type compressedBodyChunk [compressedBodyChunkSize]byte

// compressedBodyChunkPool holds the chunks of known-length compressed bodies. Bodies on this path
// are over the large-payload threshold, so reusing chunks avoids a fresh allocation of the whole
// body per request. A chunk's bytes are not cleared on release: only the part a body filled is read.
var compressedBodyChunkPool = sync.Pool{New: func() any { return new(compressedBodyChunk) }}

// readCompressedBody reads a compressed request body of contentLength bytes (-1 when chunked)
// from its stream, refusing one over maxBytes, and returns a reader over it. A known length is
// read into pooled chunks of compressedBodyChunkSize, so a client that declares a large body but
// sends little holds one chunk, not a buffer of the declared size, and each byte is copied once
// (from the stream into its chunk). The reader returns each chunk to the pool once it has handed
// out the chunk's last byte (see pooledChunkReader).
func readCompressedBody(stream io.Reader, contentLength, maxBytes int) (io.Reader, error) {
	if contentLength > maxBytes {
		return nil, errCompressedBodyTooLarge
	}
	if contentLength >= 0 {
		r := &pooledChunkReader{
			chunks: make([]*compressedBodyChunk, 0, (contentLength+compressedBodyChunkSize-1)/compressedBodyChunkSize),
			size:   contentLength,
		}
		for remaining := contentLength; remaining > 0; {
			chunk := compressedBodyChunkPool.Get().(*compressedBodyChunk)
			n := min(remaining, compressedBodyChunkSize)
			if _, err := io.ReadFull(stream, chunk[:n]); err != nil {
				compressedBodyChunkPool.Put(chunk)
				r.release()
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return nil, fmt.Errorf("read compressed request body: %w", err)
			}
			r.chunks = append(r.chunks, chunk)
			remaining -= n
		}
		return r, nil
	}
	b, err := io.ReadAll(io.LimitReader(stream, int64(maxBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("read compressed request body: %w", err)
	}
	if len(b) > maxBytes {
		return nil, errCompressedBodyTooLarge
	}
	return bytes.NewReader(b), nil
}

// pooledChunkReader reads size bytes held in pooled chunks, in order: every chunk is full except
// the last. It returns a chunk to compressedBodyChunkPool as soon as the chunk's last byte has been
// read or written out. Nothing else holds a chunk (Read copies out of it and an io.Writer must not
// retain what it is given), so a chunk is never reused while it can still be read. A body that is
// not read to the end keeps its unread chunks until the garbage collector frees them.
type pooledChunkReader struct {
	chunks []*compressedBodyChunk
	off    int // read offset in chunks[0]
	size   int // bytes not yet read
}

// current returns the unread bytes of the first chunk.
func (r *pooledChunkReader) current() []byte {
	return r.chunks[0][r.off:min(compressedBodyChunkSize, r.off+r.size)]
}

// advance marks n bytes of the first chunk read and releases the chunk once it is used up.
func (r *pooledChunkReader) advance(n int) {
	r.off += n
	r.size -= n
	if r.off == compressedBodyChunkSize || r.size == 0 {
		compressedBodyChunkPool.Put(r.chunks[0])
		r.chunks[0] = nil
		r.chunks = r.chunks[1:]
		r.off = 0
	}
}

func (r *pooledChunkReader) Read(p []byte) (int, error) {
	if r.size == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.current())
	r.advance(n)
	return n, nil
}

// WriteTo writes the unread bytes to w chunk by chunk, without an intermediate buffer.
func (r *pooledChunkReader) WriteTo(w io.Writer) (int64, error) {
	var total int64
	for r.size > 0 {
		n, err := w.Write(r.current())
		total += int64(n)
		if n > 0 {
			r.advance(n)
		}
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// release returns every chunk the reader still holds, on the error path before it is handed out.
func (r *pooledChunkReader) release() {
	for i, chunk := range r.chunks {
		compressedBodyChunkPool.Put(chunk)
		r.chunks[i] = nil
	}
	r.chunks, r.off, r.size = nil, 0, 0
}

var errRequestBodyTooLarge = errors.New("decompressed request body exceeds max allowed size")

// limitedBodyReader fails with errRequestBodyTooLarge once more than max bytes
// have been read, unlike io.LimitedReader which silently reports EOF at the cap.
type limitedBodyReader struct {
	r         io.Reader
	remaining int64
}

// newLimitedBodyReader wraps r so that reading past maxRequestBodyBytes is an
// error rather than a truncation. A non-positive limit falls back to 100 MB.
func newLimitedBodyReader(r io.Reader, maxRequestBodyBytes int) *limitedBodyReader {
	if maxRequestBodyBytes <= 0 {
		maxRequestBodyBytes = 100 * 1024 * 1024 // 100 MB hard cap
	}
	// One byte of headroom: reading exactly max bytes is fine, the (max+1)th
	// byte is what proves the body exceeds the limit.
	return &limitedBodyReader{r: r, remaining: int64(maxRequestBodyBytes) + 1}
}

func (l *limitedBodyReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, errRequestBodyTooLarge
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

var errDecompressionBudgetExhausted = errors.New("decompressed request bytes in flight exceed the process budget")

// budgetedReader charges every byte it hands out to budget, failing with
// errDecompressionBudgetExhausted once the budget cannot cover them. The caller releases charged.
type budgetedReader struct {
	r       io.Reader
	budget  *semaphore.Weighted
	charged int64
}

func (b *budgetedReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		if !b.budget.TryAcquire(int64(n)) {
			return 0, errDecompressionBudgetExhausted
		}
		b.charged += int64(n)
	}
	return n, err
}

// decodeRequestBodyWithLimit decodes the request body with a limit on the size of the body. With
// a non-nil budget the decoded bytes are charged to it as they are produced; charged is what the
// caller must release, whether or not decoding succeeded.
func decodeRequestBodyWithLimit(req *fasthttp.Request, maxRequestBodyBytes int, budget *semaphore.Weighted) (body []byte, charged int64, err error) {
	encoding := strings.ToLower(strings.TrimSpace(string(req.Header.ContentEncoding())))
	bodyReader := bytes.NewReader(req.Body())

	var reader io.Reader = bodyReader
	cleanup := func() {}
	if encoding != "" {
		reader, cleanup, err = newDecompressReader(bodyReader, encoding)
		if err != nil {
			return nil, 0, err
		}
	}
	defer cleanup()

	var budgeted *budgetedReader
	if budget != nil {
		budgeted = &budgetedReader{r: reader, budget: budget}
		reader = budgeted
	}
	body, err = io.ReadAll(newLimitedBodyReader(reader, maxRequestBodyBytes))
	if budgeted != nil {
		charged = budgeted.charged
	}
	if err != nil {
		return nil, charged, err
	}
	return body, charged, nil
}

// newDecompressReader wraps r with a decompression reader for the given encoding.
// All encodings use pooled readers from core/providers/utils. The returned cleanup
// function must be called when the reader is no longer needed.
func newDecompressReader(r io.Reader, encoding string) (io.Reader, func(), error) {
	switch encoding {
	case "gzip":
		gz, err := providerUtils.AcquireGzipReader(r)
		if err != nil {
			return nil, nil, err
		}
		return gz, func() { providerUtils.ReleaseGzipReader(gz) }, nil
	case "deflate":
		fr, err := providerUtils.AcquireFlateReader(r)
		if err != nil {
			return nil, nil, err
		}
		return fr, func() { providerUtils.ReleaseFlateReader(fr) }, nil
	case "br":
		br := providerUtils.AcquireBrotliReader(r)
		return br, func() { providerUtils.ReleaseBrotliReader(br) }, nil
	case "zstd":
		dec, err := providerUtils.AcquireZstdDecoder(r)
		if err != nil {
			return nil, nil, err
		}
		return dec, func() { providerUtils.ReleaseZstdDecoder(dec) }, nil
	default:
		return nil, nil, fmt.Errorf("%w: %q", fasthttp.ErrContentEncodingUnsupported, encoding)
	}
}

// TransportPreAuthInterceptorMiddleware runs the pre-auth phase of the plugin pipeline.
// It converts the fasthttp request to a serializable HTTPRequest, runs every plugin implementing
// HTTPTransportPreAuthHook, and applies modifications back to the fasthttp context — so the
// authentication middlewares that run next observe them. This is the seam for plugins whose job is
// to supply or translate the credentials authentication reads (deriving a virtual key from an
// upstream identity header, say). Everything else belongs in TransportInterceptorMiddleware, which
// runs after authentication and can see the resolved caller.
//
// The phase carries the same request shape as TransportInterceptorMiddleware, body included, so a
// hook can move between the two by renaming. That means the body is snapshotted before the caller
// is authenticated: a request authentication goes on to reject has already been copied once here.
// Large payloads are still skipped — fasthttpToHTTPRequest honours the large-payload threshold, so
// the threshold middleware must run before this one.
//
// There is no post-hook counterpart. HTTPTransportPostHook pairs with HTTPTransportPreHook, and a
// request rejected by authentication runs neither.
func TransportPreAuthInterceptorMiddleware(config *lib.Config) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			plugins := config.GetLoadedHTTPTransportPlugins()
			if len(plugins) == 0 {
				next(ctx)
				return
			}
			// Get or create BifrostContext from fasthttp context
			bifrostCtx := getBifrostContextFromFastHTTP(ctx)
			// Transport hooks run before the inference path stamps the catalog, so stamp it
			// here too — otherwise ctx.GetModelInfo would be nil in HTTPTransportPreAuthHook
			// but populated in every other hook.
			if config.ModelCatalog != nil {
				bifrostCtx.SetValue(schemas.BifrostContextKeyModelCatalog, config.ModelCatalog)
			}
			// Acquire pooled request
			req := schemas.AcquireHTTPRequest()
			defer schemas.ReleaseHTTPRequest(req)
			fasthttpToHTTPRequest(ctx, req)
			// Run plugin pre-auth interceptors
			for _, plugin := range plugins {
				pluginName := plugin.GetName()
				pluginCtx := bifrostCtx.WithPluginScope(&pluginName)
				resp, err := plugin.HTTPTransportPreAuthHook(pluginCtx, req)
				pluginCtx.ReleasePluginScope()
				if err != nil {
					// Short-circuit with error — drain plugin logs before returning
					appendTransportPluginLogs(ctx, bifrostCtx.DrainPluginLogs())
					ctx.SetStatusCode(fasthttp.StatusInternalServerError)
					ctx.SetBodyString(err.Error())
					_ = runTransportResponseHeadersHooks(ctx, plugins, bifrostCtx, req)
					return
				}
				if resp != nil {
					// Short-circuit with response — drain plugin logs before returning
					appendTransportPluginLogs(ctx, bifrostCtx.DrainPluginLogs())
					applyHTTPResponseToCtx(ctx, resp)
					_ = runTransportResponseHeadersHooks(ctx, plugins, bifrostCtx, req)
					return
				}
				// If we got here, the plugin may have modified req in-place
			}
			// Drain pre-auth plugin logs and store on fasthttp context for trace attachment
			appendTransportPluginLogs(ctx, bifrostCtx.DrainPluginLogs())
			// Apply modifications back to fasthttp context. A plugin that rewrote the method
			// or path has already been failed with 409; running the rest of the chain would
			// serve a response the transport just rejected.
			if !applyHTTPRequestToCtx(ctx, req) {
				_ = runTransportResponseHeadersHooks(ctx, plugins, bifrostCtx, req)
				return
			}
			// Adding user values so later middlewares, hooks and handlers observe anything
			// a pre-auth plugin stashed on the context.
			for key, value := range bifrostCtx.GetUserValues() {
				ctx.SetUserValue(key, value)
			}
			retainRealtimeTurnValues(ctx, bifrostCtx)
			next(ctx)
		}
	}
}

// TransportInterceptorMiddleware runs all plugin HTTP transport interceptors.
// It converts the fasthttp request to a serializable HTTPRequest, runs all plugin interceptors,
// and applies any modifications back to the fasthttp context.
func TransportInterceptorMiddleware(config *lib.Config) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			plugins := config.GetLoadedHTTPTransportPlugins()
			if len(plugins) == 0 {
				next(ctx)
				return
			}
			// Get or create BifrostContext from fasthttp context
			bifrostCtx := getBifrostContextFromFastHTTP(ctx)
			// Transport pre-hooks run before the inference path stamps the
			// catalog, so stamp it here too — otherwise ctx.GetModelInfo would
			// be nil in HTTPTransportPreHook but populated in every other hook.
			if config.ModelCatalog != nil {
				bifrostCtx.SetValue(schemas.BifrostContextKeyModelCatalog, config.ModelCatalog)
			}
			// Acquire pooled request
			req := schemas.AcquireHTTPRequest()
			defer schemas.ReleaseHTTPRequest(req)
			fasthttpToHTTPRequest(ctx, req)
			// Run plugin interceptors
			for _, plugin := range plugins {
				pluginName := plugin.GetName()
				pluginCtx := bifrostCtx.WithPluginScope(&pluginName)
				st, sh := startTransportPluginSpan(ctx, pluginName, "transportprehook")
				resp, err := plugin.HTTPTransportPreHook(pluginCtx, req)
				endTransportPluginSpan(st, sh, err)
				pluginCtx.ReleasePluginScope()
				if err != nil {
					// Short-circuit with error — drain plugin logs before returning
					appendTransportPluginLogs(ctx, bifrostCtx.DrainPluginLogs())
					ctx.SetStatusCode(fasthttp.StatusInternalServerError)
					ctx.SetBodyString(err.Error())
					_ = runTransportResponseHeadersHooks(ctx, plugins, bifrostCtx, req)
					return
				}
				if resp != nil {
					// Short-circuit with response — drain plugin logs before returning
					appendTransportPluginLogs(ctx, bifrostCtx.DrainPluginLogs())
					applyHTTPResponseToCtx(ctx, resp)
					_ = runTransportResponseHeadersHooks(ctx, plugins, bifrostCtx, req)
					return
				}
				// If we got here, the plugin may have modified req in-place
			}
			// Drain pre-hook plugin logs and store on fasthttp context for trace attachment
			appendTransportPluginLogs(ctx, bifrostCtx.DrainPluginLogs())
			// Apply modifications back to fasthttp context. A plugin that rewrote the method
			// or path has already been failed with 409; running the handler anyway would
			// serve a response the transport just rejected.
			if !applyHTTPRequestToCtx(ctx, req) {
				_ = runTransportResponseHeadersHooks(ctx, plugins, bifrostCtx, req)
				return
			}
			// Adding user values
			for key, value := range bifrostCtx.GetUserValues() {
				ctx.SetUserValue(key, value)
			}
			retainRealtimeTurnValues(ctx, bifrostCtx)
			next(ctx)

			deferred, _ := ctx.UserValue(schemas.BifrostContextKeyDeferTraceCompletion).(bool)
			if !deferred && len(plugins) > 0 {
				_ = runTransportPostHooks(ctx, plugins, bifrostCtx, true)
			}
			// This is the last synchronous point before fasthttp serializes the response.
			// Streaming handlers may already have attached a body reader, but no response
			// headers are written to the connection until the middleware chain returns.
			_ = runTransportResponseHeadersHooks(ctx, plugins, bifrostCtx, req)

			// For streaming responses, store a callback to run post-hooks after the stream ends.
			// The streaming handler calls this BEFORE reader.Done() so that errors can
			// still be sent as SSE events. applyResponse=false because the response is
			// already on the wire and mutating ctx.Response would corrupt the chunked stream.
			//
			// IMPORTANT: The callback must NOT access ctx — fasthttp recycles RequestCtx
			// after the response body stream completes. All needed data is eagerly captured
			// here (while ctx is still valid) and passed through the closure.
			if deferred {
				// Verify the completer slot exists before allocating pooled snapshots.
				// The streaming handler pre-allocates this *atomic.Value; if absent,
				// skip work to avoid leaking pooled HTTPRequest/HTTPResponse objects.
				slot, ok := ctx.UserValue(schemas.BifrostContextKeyTransportPostHookCompleter).(*atomic.Value)
				if !ok {
					return
				}

				// Eagerly snapshot request/response from ctx before it can be recycled.
				capturedReq := lib.BuildHTTPRequestFromFastHTTP(ctx)
				capturedResp := lib.BuildHTTPResponseFromFastHTTP(ctx)
				// Snapshot pre-hook transport plugin logs already accumulated on ctx.
				var preHookLogs []schemas.PluginLogEntry
				if logs, ok := ctx.UserValue(schemas.BifrostContextKeyTransportPluginLogs).([]schemas.PluginLogEntry); ok {
					preHookLogs = logs
				}

				// Capture the tracer and trace/root-span ids while ctx is still live so the
				// deferred post-hooks can be timed after ctx is recycled. spanParentCtx is a
				// minimal context carrying just what StartSpanID reads (trace id + parent id).
				var spanTracer schemas.Tracer
				var spanParentCtx context.Context
				if t, ok := ctx.UserValue(schemas.BifrostContextKeyTracer).(schemas.Tracer); ok && t != nil {
					if traceID, _ := ctx.UserValue(schemas.BifrostContextKeyTraceID).(string); traceID != "" {
						rootSpanID, _ := ctx.UserValue(schemas.BifrostContextKeySpanID).(string)
						spanTracer = t
						spanParentCtx = context.WithValue(context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID), schemas.BifrostContextKeySpanID, rootSpanID)
					}
				}

				completer := func() ([]schemas.PluginLogEntry, error) {
					defer schemas.ReleaseHTTPRequest(capturedReq)
					defer schemas.ReleaseHTTPResponse(capturedResp)
					postHookLogs, err := runTransportPostHooksCaptured(capturedReq, capturedResp, plugins, bifrostCtx, spanTracer, spanParentCtx)
					allLogs := preHookLogs
					if len(postHookLogs) > 0 {
						allLogs = append(allLogs, postHookLogs...)
					}
					return allLogs, err
				}

				// Store the completer in the atomic.Value slot that the streaming handler
				// placed on ctx. The goroutine reads from its closure-captured copy of
				// the slot, avoiding any ctx access after the handler returns.
				slot.Store(completer)
				return
			}

		}
	}
}

// runTransportResponseHeadersHooks runs the pre-commit response-header
// hooks in reverse plugin order and applies their mutations to the live fasthttp
// response. The RequestCtx is only used synchronously while it is still owned by
// the handler goroutine.
func runTransportResponseHeadersHooks(ctx *fasthttp.RequestCtx, plugins []schemas.HTTPTransportPlugin, bifrostCtx *schemas.BifrostContext, req *schemas.HTTPRequest) error {
	if len(plugins) == 0 {
		return nil
	}

	resp := schemas.AcquireHTTPResponseMetadata()
	defer schemas.ReleaseHTTPResponseMetadata(resp)
	// original is the pre-hook snapshot; only entries the hooks changed are written back.
	original := schemas.AcquireHTTPResponseMetadata()
	defer schemas.ReleaseHTTPResponseMetadata(original)
	resp.StatusCode = ctx.Response.StatusCode()
	for key, value := range ctx.Response.Header.All() {
		resp.Headers[string(key)] = string(value)
		original.Headers[string(key)] = string(value)
	}

	var hookErr error
	for i := len(plugins) - 1; i >= 0; i-- {
		plugin := plugins[i]
		pluginName := plugin.GetName()
		pluginCtx := bifrostCtx.WithPluginScope(&pluginName)
		st, sh := startTransportPluginSpan(ctx, pluginName, "transportresponseheadershook")
		err := plugin.HTTPTransportResponseHeadersHook(pluginCtx, req, resp)
		endTransportPluginSpan(st, sh, err)
		pluginCtx.ReleasePluginScope()
		if err != nil {
			logger.Warn("error in HTTPTransportResponseHeadersHook for plugin %s: %s", pluginName, err.Error())
			hookErr = fmt.Errorf("transport response-headers hook plugin %s: %w", pluginName, err)
			break
		}
	}

	applyHTTPResponseMetadataToCtx(ctx, original, resp)
	appendTransportPluginLogs(ctx, bifrostCtx.DrainPluginLogs())
	return hookErr
}

// applyHTTPResponseMetadataToCtx applies only the additions, replacements, and
// deletions made relative to original, so untouched repeated headers (Link,
// Set-Cookie) keep every value. Framing headers stay transport-controlled.
func applyHTTPResponseMetadataToCtx(ctx *fasthttp.RequestCtx, original, resp *schemas.HTTPResponseMetadata) {
	if resp == nil {
		return
	}

	for key := range original.Headers {
		if isTransportControlledHeader(key) {
			continue
		}
		if !responseMetadataHasHeader(resp, key) {
			ctx.Response.Header.Del(key)
		}
	}
	for key, value := range resp.Headers {
		if isTransportControlledHeader(key) {
			continue
		}
		if responseMetadataHasHeader(original, key) && original.Header(key) == value {
			continue
		}
		// Del first: Set only replaces the first value of a repeated header.
		ctx.Response.Header.Del(key)
		ctx.Response.Header.Set(key, value)
	}
}

func responseMetadataHasHeader(resp *schemas.HTTPResponseMetadata, key string) bool {
	for candidate := range resp.Headers {
		if strings.EqualFold(candidate, key) {
			return true
		}
	}
	return false
}

func isTransportControlledHeader(key string) bool {
	switch strings.ToLower(key) {
	case "content-length", "transfer-encoding", "connection":
		return true
	default:
		return false
	}
}

// runTransportPostHooks runs HTTPTransportPostHook for all plugins in reverse order,
// drains plugin logs, and applies the response back to the fasthttp context.
// Used for both non-streaming (inline) and streaming (deferred callback) paths.
//
// Transport-level plugin logs are stored in fasthttp UserValues (keyed by
// BifrostContextKeyTransportPluginLogs) rather than directly on BifrostContext,
// because transport hooks operate at the fasthttp layer before/after the core
// BifrostContext lifecycle. These logs are merged into the trace by the
// TracingMiddleware at trace completion, alongside core-level plugin logs
// which travel through BifrostContext → Trace → AttachPluginLogs.
func runTransportPostHooks(ctx *fasthttp.RequestCtx, plugins []schemas.HTTPTransportPlugin, bifrostCtx *schemas.BifrostContext, applyResponse bool) error {
	shouldApplyShortCircuit := applyResponse
	httpResp := schemas.AcquireHTTPResponse()
	defer schemas.ReleaseHTTPResponse(httpResp)
	fasthttpResponseToHTTPResponse(ctx, httpResp)

	// Build request from current fasthttp state (original pooled req may have been released)
	req := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(req)
	fasthttpToHTTPRequest(ctx, req)

	// Run http post-hooks in reverse order
	for i := len(plugins) - 1; i >= 0; i-- {
		plugin := plugins[i]
		pluginName := plugin.GetName()
		pluginCtx := bifrostCtx.WithPluginScope(&pluginName)
		st, sh := startTransportPluginSpan(ctx, pluginName, "transportposthook")
		err := plugin.HTTPTransportPostHook(pluginCtx, req, httpResp)
		endTransportPluginSpan(st, sh, err)
		pluginCtx.ReleasePluginScope()
		if err != nil {
			logger.Warn("error in HTTPTransportPostHook for plugin %s: %s", pluginName, err.Error())
			// Drain plugin logs before returning on error
			appendTransportPluginLogs(ctx, bifrostCtx.DrainPluginLogs())
			if shouldApplyShortCircuit {
				applyHTTPPostHookResponseToCtx(ctx, httpResp)
			}
			return fmt.Errorf("transport post-hook plugin %s: %w", pluginName, err)
		}
	}
	// Drain post-hook plugin logs and merge with the earlier phases' logs
	appendTransportPluginLogs(ctx, bifrostCtx.DrainPluginLogs())
	if shouldApplyShortCircuit {
		applyHTTPPostHookResponseToCtx(ctx, httpResp)
	}
	return nil
}

// runTransportPostHooksCaptured is the goroutine-safe variant of runTransportPostHooks.
// It uses pre-captured HTTPRequest and HTTPResponse snapshots instead of reading from
// a fasthttp RequestCtx, which may have been recycled by the time this runs in a
// streaming goroutine. Returns accumulated plugin logs (instead of writing them to
// ctx.UserValue) so the caller can forward them to the trace completer.
// spanTracer/spanParentCtx (captured before the fasthttp ctx was recycled) let each
// post-hook be timed as a plugin.<name>.transportposthook span nested under the root;
// both are nil when no trace is active and the hooks run untimed.
func runTransportPostHooksCaptured(capturedReq *schemas.HTTPRequest, capturedResp *schemas.HTTPResponse, plugins []schemas.HTTPTransportPlugin, bifrostCtx *schemas.BifrostContext, spanTracer schemas.Tracer, spanParentCtx context.Context) ([]schemas.PluginLogEntry, error) {
	// Clone into fresh pooled objects so plugins can mutate without affecting the snapshots.
	req := schemas.AcquireHTTPRequest()
	defer schemas.ReleaseHTTPRequest(req)
	req.Method = capturedReq.Method
	req.Path = capturedReq.Path

	maps.Copy(req.Headers, capturedReq.Headers)
	maps.Copy(req.Query, capturedReq.Query)
	maps.Copy(req.PathParams, capturedReq.PathParams)

	httpResp := schemas.AcquireHTTPResponse()
	defer schemas.ReleaseHTTPResponse(httpResp)
	httpResp.StatusCode = capturedResp.StatusCode
	for k, v := range capturedResp.Headers {
		httpResp.Headers[k] = v
	}

	var allLogs []schemas.PluginLogEntry

	// Run http post-hooks in reverse order
	for i := len(plugins) - 1; i >= 0; i-- {
		plugin := plugins[i]
		pluginName := plugin.GetName()
		pluginCtx := bifrostCtx.WithPluginScope(&pluginName)
		var sh schemas.SpanHandle
		if spanTracer != nil {
			_, sh = spanTracer.StartSpanID(spanParentCtx, transportPluginSpanName(pluginName, "transportposthook"), schemas.SpanKindPlugin)
		}
		err := plugin.HTTPTransportPostHook(pluginCtx, req, httpResp)
		endTransportPluginSpan(spanTracer, sh, err)
		pluginCtx.ReleasePluginScope()
		if err != nil {
			logger.Warn("error in HTTPTransportPostHook for plugin %s: %s", pluginName, err.Error())
			if postHookLogs := bifrostCtx.DrainPluginLogs(); len(postHookLogs) > 0 {
				allLogs = append(allLogs, postHookLogs...)
			}
			return allLogs, fmt.Errorf("transport post-hook plugin %s: %w", pluginName, err)
		}
	}
	// Drain post-hook plugin logs
	if postHookLogs := bifrostCtx.DrainPluginLogs(); len(postHookLogs) > 0 {
		allLogs = append(allLogs, postHookLogs...)
	}
	return allLogs, nil
}

// getBifrostContextFromFastHTTP gets or creates a BifrostContext from fasthttp context.
func getBifrostContextFromFastHTTP(ctx *fasthttp.RequestCtx) *schemas.BifrostContext {
	return schemas.NewBifrostContext(ctx, schemas.NoDeadline)
}

// fasthttpToHTTPRequest populates a pooled HTTPRequest from fasthttp context.
// Path is the raw request path (PathOriginal), the one fasthttp/router dispatched
// on, so a plugin that decides by path sees the route that will actually run.
func fasthttpToHTTPRequest(ctx *fasthttp.RequestCtx, req *schemas.HTTPRequest) {
	req.Method = string(ctx.Method())
	req.Path = string(ctx.Request.URI().PathOriginal())

	// Copy headers, collecting repeated values so each combined string is built once.
	var extraHeaderValues map[string][]string
	for key, value := range ctx.Request.Header.All() {
		keyStr := string(key)
		if _, ok := req.Headers[keyStr]; ok {
			if extraHeaderValues == nil {
				extraHeaderValues = make(map[string][]string)
			}
			extraValues, repeated := extraHeaderValues[keyStr]
			if !repeated {
				req.MarkHeaderCombined(keyStr)
			}
			extraHeaderValues[keyStr] = append(extraValues, string(value))
			continue
		}
		req.Headers[keyStr] = string(value)
	}
	for key, values := range extraHeaderValues {
		req.Headers[key] += ", " + strings.Join(values, ", ")
	}

	// Copy query params
	for key, value := range ctx.Request.URI().QueryArgs().All() {
		req.Query[string(key)] = string(value)
	}

	// Copy path parameters from user values
	// The fasthttp router stores path variables (like {file_id}, {model}) as user values
	// We extract all string user values that are likely path parameters
	ctx.VisitUserValuesAll(func(key, value any) {
		// Only process string keys and string values
		keyStr, keyIsString := key.(string)
		valueStr, valueIsString := value.(string)
		if !keyIsString || !valueIsString {
			return
		}
		// Skip internal Bifrost system keys and tracing keys
		if strings.HasPrefix(keyStr, "bifrost-") ||
			keyStr == "BifrostContextKeyRequestID" ||
			keyStr == "trace_id" ||
			keyStr == "span_id" {
			return
		}
		// Store as path parameter
		req.PathParams[keyStr] = valueStr
	})

	switch pluginRequestBodyMode(ctx) {
	case pluginBodySkip:
		return
	case pluginBodySource:
		req.BodySource = multipartFormBodySource{ctx: ctx}
		return
	}
	body := ctx.Request.Body()
	if len(body) > 0 {
		req.Body = make([]byte, len(body))
		copy(req.Body, body)
	}
}

// pluginBodyMode is how fasthttpToHTTPRequest gives the request body to transport plugins.
type pluginBodyMode int

const (
	pluginBodyCopy   pluginBodyMode = iota // copied into HTTPRequest.Body
	pluginBodySkip                         // a large payload streamed to the provider: not given
	pluginBodySource                       // a multipart form: given as HTTPRequest.BodySource
)

// pluginRequestBodyMode picks how transport plugins see the request body.
//
// Large payloads are not given at all. The threshold is checked first (set by
// RequestThresholdMiddleware before this middleware runs) because the large-payload-mode flag is
// only set later inside the handler hook. A body over the threshold, or of unknown length
// (streaming/chunked, e.g. after streaming decompression deletes the header), is skipped.
//
// Multipart forms are given as a stream. fasthttp parses a multipart body while reading the
// request and keeps files over 16 MB in temp files, so copying it into HTTPRequest.Body means
// rebuilding the whole form in memory, once per transport phase, and writing that copy back
// deletes the temp files and makes the handler parse the form again fully in memory. A 55 MB
// Files API upload cost ~500 MiB that way.
func pluginRequestBodyMode(ctx *fasthttp.RequestCtx) pluginBodyMode {
	if threshold, ok := ctx.UserValue(schemas.BifrostContextKeyLargePayloadRequestThreshold).(int64); ok && threshold > 0 {
		cl := int64(ctx.Request.Header.ContentLength())
		if cl > threshold || cl < 0 {
			return pluginBodySkip
		}
	}
	if isLargePayload, ok := ctx.UserValue(schemas.BifrostContextKeyLargePayloadMode).(bool); ok && isLargePayload {
		return pluginBodySkip
	}
	if len(ctx.Request.Header.MultipartFormBoundary()) > 0 {
		return pluginBodySource
	}
	return pluginBodyCopy
}

// multipartFormBodySource streams a request's multipart form for transport plugins, through
// schemas.NewMultipartFormBodySource: the parsed form is serialized as it is read, its files from
// their temp files, so it is never held in memory as one body. The form is the request's shared
// parse (lib.SharedMultipartForm): the one fasthttp parsed while reading the request, the one the
// passthrough route already parsed, or one parsed on the first Open and cached on the request,
// where the handler reuses it. Nothing is parsed until a plugin opens the body, so Size is unknown
// (-1).
type multipartFormBodySource struct {
	ctx *fasthttp.RequestCtx
}

func (s multipartFormBodySource) Size() int64 { return -1 }

func (s multipartFormBodySource) Open() (io.ReadCloser, error) {
	form, types, err := lib.SharedMultipartForm(s.ctx)
	if err != nil {
		return nil, err
	}
	src, err := schemas.NewMultipartFormBodySource(form, string(s.ctx.Request.Header.MultipartFormBoundary()), types)
	if err != nil {
		return nil, err
	}
	return src.Open()
}

// applyHTTPRequestToCtx applies modifications from HTTPRequest back to fasthttp context.
// Reports false when a plugin rewrote the method or path: the request has already been
// failed with 409 and the caller must stop.
func applyHTTPRequestToCtx(ctx *fasthttp.RequestCtx, req *schemas.HTTPRequest) bool {
	// If path/method is different, throw error
	if req.Method != string(ctx.Method()) || req.Path != string(ctx.Request.URI().PathOriginal()) {
		logger.Error("request method/path mismatch: %s %s != %s %s", req.Method, req.Path, string(ctx.Method()), string(ctx.Request.URI().PathOriginal()))
		SendError(ctx, fasthttp.StatusConflict, "request method/path was modified by a plugin, this is not allowed")
		return false
	}
	// How the body reached the plugins, decided before their headers are applied: a plugin that
	// rewrites Content-Type must not turn a multipart upload into a body compared byte by byte.
	bodyMode := pluginRequestBodyMode(ctx)
	// req started as a copy of every request header and query parameter, so a name it no
	// longer holds was removed by a plugin. Removals go first: a plugin that re-adds a header
	// under a different case keeps the value it set.
	for _, key := range removedKeys(ctx.Request.Header.All(), req.Headers, true) {
		ctx.Request.Header.Del(key)
	}
	for _, key := range removedKeys(ctx.Request.URI().QueryArgs().All(), req.Query, false) {
		ctx.Request.URI().QueryArgs().Del(key)
	}
	// Apply headers
	for key, value := range req.Headers {
		// Set replaces only the first ordinary header value. Remove all original values
		// only when conversion combined them into a single plugin-visible value.
		if req.HeaderWasCombined(key) {
			ctx.Request.Header.Del(key)
		}
		ctx.Request.Header.Set(key, value)
	}
	// Apply query params
	for key, value := range req.Query {
		ctx.Request.URI().QueryArgs().Set(key, value)
	}
	// Apply the body only when a plugin changed it: rewriting an unchanged body is a full copy,
	// and on a multipart request it deletes the parsed form's temp files. Where the body was not
	// copied into req.Body, a non-nil Body can only have been set by a plugin, and comparing
	// would read the very body the copy was skipped for.
	if req.Body != nil && (bodyMode != pluginBodyCopy || !bytes.Equal(req.Body, ctx.Request.Body())) {
		ctx.Request.SetBody(req.Body)
		// A form parsed from the old body (a plugin read the upload) describes bytes that are gone.
		lib.ResetMultipartForm(ctx)
	}
	return true
}

// appendTransportPluginLogs accumulates transport-layer plugin logs on the fasthttp context
// for trace attachment. Every phase (pre-auth, pre-hook, post-hook) drains into the same slot,
// so this appends rather than overwrites — otherwise a later phase would drop the earlier
// phases' logs.
func appendTransportPluginLogs(ctx *fasthttp.RequestCtx, logs []schemas.PluginLogEntry) {
	if len(logs) == 0 {
		return
	}
	if existing, ok := ctx.UserValue(schemas.BifrostContextKeyTransportPluginLogs).([]schemas.PluginLogEntry); ok {
		ctx.SetUserValue(schemas.BifrostContextKeyTransportPluginLogs, append(existing, logs...))
		return
	}
	ctx.SetUserValue(schemas.BifrostContextKeyTransportPluginLogs, logs)
}

// removedKeys lists the names in all that kept no longer holds, comparing header names
// without case when fold is set. Transport-controlled headers are never listed. It allocates
// only when something was removed.
func removedKeys(all iter.Seq2[[]byte, []byte], kept map[string]string, fold bool) []string {
	var removed []string
	for key := range all {
		if _, ok := kept[string(key)]; ok {
			continue
		}
		name := string(key)
		if fold && (isTransportControlledHeader(name) || hasKeyFold(kept, name)) {
			continue
		}
		removed = append(removed, name)
	}
	return removed
}

func hasKeyFold(m map[string]string, key string) bool {
	for candidate := range m {
		if strings.EqualFold(candidate, key) {
			return true
		}
	}
	return false
}

// applyHTTPPostHookResponseToCtx writes the response post hooks returned. resp started as a
// copy of the response headers, so a header it no longer holds was removed by a plugin.
func applyHTTPPostHookResponseToCtx(ctx *fasthttp.RequestCtx, resp *schemas.HTTPResponse) {
	for _, key := range removedKeys(ctx.Response.Header.All(), resp.Headers, true) {
		ctx.Response.Header.Del(key)
		// fasthttp writes a default Content-Type for a body that has none; a removed one stays off.
		if strings.EqualFold(key, fasthttp.HeaderContentType) {
			ctx.Response.Header.SetNoDefaultContentType(true)
		}
	}
	applyHTTPResponseToCtx(ctx, resp)
}

// applyHTTPResponseToCtx writes a short-circuit response to fasthttp context.
func applyHTTPResponseToCtx(ctx *fasthttp.RequestCtx, resp *schemas.HTTPResponse) {
	ctx.SetStatusCode(resp.StatusCode)
	for key, value := range resp.Headers {
		ctx.Response.Header.Set(key, value)
	}
	if resp.Body != nil {
		ctx.SetBody(resp.Body)
	}
}

// fasthttpResponseToHTTPResponse populates a pooled HTTPResponse from fasthttp context.
func fasthttpResponseToHTTPResponse(ctx *fasthttp.RequestCtx, resp *schemas.HTTPResponse) {
	resp.StatusCode = ctx.Response.StatusCode()
	for key, value := range ctx.Response.Header.All() {
		resp.Headers[string(key)] = string(value)
	}
	// Skip response body copy for streaming (SSE) responses — the body is an active
	// io.Reader consumed by fasthttp's writeBodyChunked. Calling Body() would race
	// with the chunked writer (Body() drains and closes the bodyStream).
	if deferred, ok := ctx.UserValue(schemas.BifrostContextKeyDeferTraceCompletion).(bool); ok && deferred {
		return
	}
	// Same rule for any handler that installed a body stream directly without the
	// defer-trace flag, e.g. the Agent Gateway SSE bridge. Body() on a body-stream
	// response blocks until upstream EOF and drains the stream into memory, so the
	// downstream client would receive nothing until the stream ended.
	//
	// Such handlers intentionally do not use DeferTraceCompletion: that flag exists
	// for LLM/MCP streaming, whose authoritative telemetry (trace completion,
	// transport post-hooks) is produced by this middleware chain and must therefore
	// be deferred until the stream drains. The Agent Gateway records its telemetry
	// in the A2A plugin pipeline instead (per-event rows during the stream, and the
	// aggregate row with full-stream latency in PostA2A at stream end), so it needs
	// nothing deferred here — only this guard, so the post-hook body capture never
	// touches a live stream.
	if ctx.Response.IsBodyStream() {
		return
	}
	// Skip response body copy when large payload/response mode is active — the response is
	// streamed directly to the client and materializing it here would spike memory.
	if isLargePayload, ok := ctx.UserValue(schemas.BifrostContextKeyLargePayloadMode).(bool); ok && isLargePayload {
		return
	}
	if isLargeResponse, ok := ctx.UserValue(lib.FastHTTPUserValueLargeResponseMode).(bool); ok && isLargeResponse {
		return
	}
	// Also skip if response Content-Length exceeds the configured response threshold.
	if threshold, ok := ctx.UserValue(schemas.BifrostContextKeyLargeResponseThreshold).(int64); ok && threshold > 0 {
		if int64(ctx.Response.Header.ContentLength()) > threshold {
			return
		}
	}
	body := ctx.Response.Body()
	if len(body) > 0 {
		resp.Body = make([]byte, len(body))
		copy(resp.Body, body)
	}
}

// validateSession checks if a session token is valid
func validateSession(_ *fasthttp.RequestCtx, store configstore.ConfigStore, token string) bool {
	session, err := store.GetSession(context.Background(), token)
	if err != nil || session == nil {
		return false
	}
	if session.ExpiresAt.Before(time.Now()) {
		return false
	}
	return true
}

// isInferenceWSEndpoint returns true for WebSocket endpoints that should use
// standard inference auth (Bearer/Basic/VK) rather than dashboard session tokens.
func isInferenceWSEndpoint(path string) bool {
	if path == integrations.ChatGPTCodexResponsesRoute {
		return true
	}
	for strings.HasPrefix(path, "/openai/") {
		path = strings.TrimPrefix(path, "/openai")
	}

	switch path {
	case "/v1/responses",
		"/responses",
		"/v1/realtime",
		"/realtime",
		"/v1/audio/speech/stream",
		elevenlabsDialoguePath:
		return true
	default:
		return false
	}
}

func buildRealtimeTransportPathSet() map[string]struct{} {
	paths := map[string]struct{}{}
	for _, path := range integrations.OpenAIRealtimePaths("") {
		paths[path] = struct{}{}
	}
	for _, path := range integrations.OpenAIRealtimePaths("/openai") {
		paths[path] = struct{}{}
	}
	for _, path := range integrations.OpenAIRealtimeWebRTCCallsPaths("") {
		paths[path] = struct{}{}
	}
	for _, path := range integrations.OpenAIRealtimeWebRTCCallsPaths("/openai") {
		paths[path] = struct{}{}
	}
	for _, path := range integrations.GenAIRealtimePaths("/genai") {
		paths[path] = struct{}{}
	}
	for _, path := range integrations.GenAIVertexRealtimePaths("/genai") {
		paths[path] = struct{}{}
	}
	paths[elevenlabsScribePath] = struct{}{}
	return paths
}

func isRealtimeTransportEndpoint(path string) bool {
	_, ok := realtimeTransportPaths[path]
	return ok
}

func hasVirtualKeyCredential(ctx *fasthttp.RequestCtx) bool {
	return virtualKeyFromHeaders(ctx) != ""
}

// virtualKeyFromHeaders is the virtual key the request presents in a header, or
// "" when it presents none.
func virtualKeyFromHeaders(ctx *fasthttp.RequestCtx) string {
	// x-bf-vk mirrors the canonical VK parser (lib.ConvertToBifrostContext): any
	// non-empty value is accepted, no sk-bf- prefix required — the header itself
	// is the signal, not the value shape.
	if vkHeader := strings.TrimSpace(string(ctx.Request.Header.Peek(string(schemas.BifrostContextKeyVirtualKey)))); vkHeader != "" {
		return vkHeader
	}

	authHeader := strings.TrimSpace(string(ctx.Request.Header.Peek("Authorization")))
	if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
		token := strings.TrimSpace(authHeader[7:])
		if token != "" && strings.HasPrefix(strings.ToLower(token), governance.VirtualKeyPrefix) {
			return token
		}
	}

	for _, header := range []string{"x-api-key", "x-goog-api-key", "api-key", "xi-api-key"} {
		if apiKey := strings.TrimSpace(string(ctx.Request.Header.Peek(header))); apiKey != "" {
			if strings.HasPrefix(strings.ToLower(apiKey), governance.VirtualKeyPrefix) {
				return apiKey
			}
		}
	}

	return ""
}

// AuthMiddleware is a middleware that handles authentication for the API.
type AuthMiddleware struct {
	store             configstore.ConfigStore
	whitelistedRoutes atomic.Pointer[[]string]
	allowedOrigins    atomic.Pointer[[]string] // client_config.allowed_origins; read while auth is disabled
	authConfig        atomic.Pointer[configstore.AuthConfig]
	wsTicketStore     *WSTicketStore
	tempTokensService *temptoken.Service // optional; when nil, temp-token fallback is disabled
	tempTokensEnabled atomic.Bool
	// bootstrapToken gates creation of the very first admin account. It is sourced
	// from operator config (config.json setup_token or the BIFROST_SETUP_TOKEN env
	// var) — never generated in-memory — so every node in a multi-node deployment
	// reads the identical value from its own config/env, and cleared permanently
	// once an admin account is created. When no token is configured, it stays nil
	// and CheckBootstrapToken fails closed: the very first admin account cannot be
	// created until the operator sets one. This closes the unauthenticated-PUT-
	// /api/config-plants-admin-credentials path while a fresh, not-yet-configured
	// instance is reachable over the network.
	bootstrapToken atomic.Pointer[string]
	setupToken     atomic.Pointer[string] // the configured setup token, kept for the life of the process
}

// InitAuthMiddleware initializes the auth middleware. clientSettings is the client settings in
// effect (lib.Config.ClientSettings); the whitelisted routes, allowed origins and temp-token
// setting start from it, and each client settings reload updates them. The tempTokens service
// is optional and still gated by client config — when nil or disabled, the
// temp-token fallback path is skipped. configuredSetupToken is the operator-
// provisioned bootstrap token resolved from config.json/env (see
// lib.resolveSetupToken); pass "" when the operator hasn't configured one.
func InitAuthMiddleware(store configstore.ConfigStore, clientSettings *configstore.ClientConfig, wsTicketStore *WSTicketStore, tempTokensService *temptoken.Service, configuredSetupToken string) (*AuthMiddleware, error) {
	if store == nil {
		return nil, fmt.Errorf("store is not present")
	}
	if clientSettings == nil {
		return nil, fmt.Errorf("client settings are not present")
	}
	authConfig, err := store.GetAuthConfig(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to get auth config from store: %v", err)
	}
	am := &AuthMiddleware{
		store:             store,
		authConfig:        atomic.Pointer[configstore.AuthConfig]{},
		wsTicketStore:     wsTicketStore,
		tempTokensService: tempTokensService,
	}

	am.authConfig.Store(authConfig)
	if configuredSetupToken != "" {
		am.setupToken.Store(&configuredSetupToken)
	}

	if authConfig == nil {
		if configuredSetupToken != "" {
			am.bootstrapToken.Store(&configuredSetupToken)
			logger.Warn("================================================================")
			logger.Warn("No admin account is configured for this Bifrost instance yet.")
			logger.Warn("Until one is created, the dashboard/API is reachable without a")
			logger.Warn("password from anyone who can route to this port. To finish setup,")
			logger.Warn("pass the configured setup token as auth_config.setup_token in the")
			logger.Warn("PUT /api/config call that creates the admin account.")
			logger.Warn("================================================================")
		} else {
			logger.Warn("================================================================")
			logger.Warn("No admin account is configured for this Bifrost instance yet, and")
			logger.Warn("no setup token is configured. Set setup_token in config.json (or")
			logger.Warn("the BIFROST_SETUP_TOKEN environment variable) before creating the")
			logger.Warn("first admin account — requests to create it will be rejected until")
			logger.Warn("a setup token is configured.")
			logger.Warn("================================================================")
		}
	}

	am.UpdateWhitelistedRoutes(clientSettings.WhitelistedRoutes)
	am.UpdateAllowedOrigins(clientSettings.AllowedOrigins)
	am.UpdateTempTokenAuthEnabled(clientSettings.MCPEnableTempTokenAuth)

	return am, nil
}

func (m *AuthMiddleware) UpdateAuthConfig(authConfig *configstore.AuthConfig) {
	m.authConfig.Store(authConfig)
}

// CheckBootstrapToken reports whether token matches the configured setup token.
// It returns true (no token required) once an admin account already exists, so
// this only ever gates the very first admin account. When no admin exists yet and
// no setup token was configured at boot, it fails closed — the first admin account
// cannot be created until the operator configures one.
func (m *AuthMiddleware) CheckBootstrapToken(token string) bool {
	if m.authConfig.Load() != nil {
		return true
	}
	current := m.bootstrapToken.Load()
	if current == nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(*current), []byte(token)) == 1
}

// ClearBootstrapToken permanently invalidates the setup token after the first admin
// account has been created successfully.
func (m *AuthMiddleware) ClearBootstrapToken() {
	m.bootstrapToken.Store(nil)
}

// CheckConfiguredSetupToken reports whether token matches the operator-configured setup
// token (config.json setup_token or BIFROST_SETUP_TOKEN). Unlike CheckBootstrapToken it does
// not open up once an admin account exists and is never cleared: it is the operator's proof
// of control for auth_config changes made while dashboard auth is disabled (see
// ConfigHandler.verifyStoredAdminCredential). It is false when no token is configured.
func (m *AuthMiddleware) CheckConfiguredSetupToken(token string) bool {
	current := m.setupToken.Load()
	if current == nil || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(*current), []byte(token)) == 1
}

// UpdateWhitelistedRoutes updates the configured whitelisted routes that bypass auth middleware.
func (m *AuthMiddleware) UpdateWhitelistedRoutes(routes []string) {
	m.whitelistedRoutes.Store(&routes)
}

// UpdateAllowedOrigins updates the allowed origins the auth-disabled branch consults
// (see refuseCrossOriginWhileAuthDisabled). Called alongside UpdateWhitelistedRoutes
// whenever the client config is reloaded.
func (m *AuthMiddleware) UpdateAllowedOrigins(origins []string) {
	m.allowedOrigins.Store(&origins)
}

// originExplicitlyAllowed reports whether origin is a localhost origin or matches an
// allowed_origins entry other than the bare "*" wildcard. A "*.example.com" pattern
// counts as explicit: the operator named that domain.
func originExplicitlyAllowed(origin string, allowedOrigins []string) bool {
	if isLocalhostOrigin(origin) {
		return true
	}
	for _, entry := range allowedOrigins {
		if entry == "*" {
			continue
		}
		if entry == origin || (strings.Contains(entry, "*") && matchesWildcardPattern(origin, entry)) {
			return true
		}
	}
	return false
}

// isSameOrigin reports whether origin names the host the request was sent to. Browsers send
// Origin on same-origin writes too, so the bundled dashboard served from any address carries its
// own origin on PUT /api/config and similar calls; that is not a cross-origin request. Hosts are
// compared case-insensitively with default ports (80 for http, 443 for https) made explicit. It
// runs on every dashboard write, so it splits the strings in place rather than parsing a URL.
func isSameOrigin(origin, host string) bool {
	scheme, rest, ok := strings.Cut(origin, "://")
	if !ok || host == "" {
		return false
	}
	var defaultPort string
	switch {
	case strings.EqualFold(scheme, "http"):
		defaultPort = "80"
	case strings.EqualFold(scheme, "https"):
		defaultPort = "443"
	default:
		return false
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	originHost, originPort, ok := splitOriginHostPort(rest, defaultPort)
	if !ok {
		return false
	}
	requestHost, requestPort, ok := splitOriginHostPort(host, defaultPort)
	return ok && originPort == requestPort && strings.EqualFold(originHost, requestHost)
}

// isOwnOrigin reports whether origin is the origin this request was sent to: isSameOrigin on
// the host, plus the scheme where the request's is known. http://host and https://host are
// different origins, so a request that arrived over HTTPS does not take a plain-http page on
// the same host for its own. The reverse is not refused: a proxy that terminates TLS without
// reporting it leaves the request looking like http while the dashboard's origin is https.
func isOwnOrigin(ctx *fasthttp.RequestCtx, origin string) bool {
	if len(origin) >= 7 && strings.EqualFold(origin[:7], "http://") && lib.RequestIsHTTPS(ctx) {
		return false
	}
	// isSameOrigin keeps neither string, so the Host bytes are viewed in place: a Host longer
	// than the 32-byte stack buffer would otherwise allocate on every call.
	host := ctx.Host()
	return isSameOrigin(origin, unsafe.String(unsafe.SliceData(host), len(host)))
}

// splitOriginHostPort splits a host[:port] (an IPv6 host in brackets) into the host and its port,
// defaultPort when none is given. ok is false for an empty host or a port that is not a number.
func splitOriginHostPort(hostport, defaultPort string) (host, port string, ok bool) {
	host, port = hostport, defaultPort
	if strings.HasPrefix(hostport, "[") {
		end := strings.IndexByte(hostport, ']')
		if end < 0 {
			return "", "", false
		}
		host, rest := hostport[1:end], hostport[end+1:]
		switch {
		case rest == "":
		case strings.HasPrefix(rest, ":"):
			port = rest[1:]
		default:
			return "", "", false
		}
		return host, port, host != "" && isPortNumber(port)
	}
	if colon := strings.LastIndexByte(hostport, ':'); colon >= 0 {
		host, port = hostport[:colon], hostport[colon+1:]
		if strings.IndexByte(host, ':') >= 0 {
			return "", "", false
		}
	}
	return host, port, host != "" && isPortNumber(port)
}

// isPortNumber reports a non-empty run of ASCII digits.
func isPortNumber(port string) bool {
	if port == "" {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	return true
}

// refuseCrossOriginWhileAuthDisabled closes the one browser path into the open
// management API. With dashboard auth disabled the API is intentionally reachable
// by anyone who can route to the port, on the assumption that network position is
// the control. A web page the operator visits has that position too, and the
// default allowed_origins of "*" would let it read and change the config from any
// origin. So while auth is disabled, a request carrying an Origin header reaches a
// management route only from a localhost origin, its own origin, or one the operator
// listed by name; the bare "*" does not count. Requests without an Origin (CLI, SDKs, same-origin
// dashboard navigation) and inference routes are unaffected. Returns true if the
// request was refused (the error response has already been written).
func (m *AuthMiddleware) refuseCrossOriginWhileAuthDisabled(ctx *fasthttp.RequestCtx) bool {
	var allowed []string
	if stored := m.allowedOrigins.Load(); stored != nil {
		allowed = *stored
	}
	return refuseCrossOriginOnOpenAPI(ctx, allowed)
}

// refuseCrossOriginOnOpenAPI is the rule behind refuseCrossOriginWhileAuthDisabled with the
// allowed origins passed in, so the no-config-store path, which has no AuthMiddleware to read
// them from, applies the same one. Returns true if the request was refused.
func refuseCrossOriginOnOpenAPI(ctx *fasthttp.RequestCtx, allowedOrigins []string) bool {
	origin := string(ctx.Request.Header.Peek("Origin"))
	if origin == "" {
		return false
	}
	if originExplicitlyAllowed(origin, allowedOrigins) || isOwnOrigin(ctx, origin) {
		return false
	}
	SendError(ctx, fasthttp.StatusForbidden, fmt.Sprintf("Cross-origin requests to the management API from %q are refused while dashboard auth is disabled; enable dashboard authentication, or list the origin explicitly in client_config.allowed_origins (localhost origins are always allowed).", origin))
	return true
}

// cookieSessionOtherOriginMessage is the 403 body for a request authenticated by the dashboard
// session cookie that a page on another origin sent. It names the cause and the remedy and never
// echoes a request header.
const cookieSessionOtherOriginMessage = "Request from another origin refused: a state-changing request or WebSocket upgrade authenticated by the dashboard session cookie must come from the dashboard's own origin or an origin listed exactly in client_config.allowed_origins; API clients should send an Authorization header instead of the cookie."

// setupSessionOtherOriginMessage is cookieSessionOtherOriginMessage for the setup session cookie. The
// setup lock takes the setup token header and never an Authorization header, so that is the remedy.
const setupSessionOtherOriginMessage = "Request from another origin refused: a state-changing request or WebSocket upgrade authenticated by the setup session cookie must come from the dashboard's own origin or an origin listed exactly in client_config.allowed_origins; API clients should send the setup token in the " + SetupTokenHeader + " header instead of the cookie."

// isCookieSessionOtherOrigin reports whether a request whose only credential is a browser
// session cookie (the dashboard session or the setup session) was sent by a page on another
// origin. Browsers attach those cookies to requests any same-site page makes, so the cookie
// alone does not show the dashboard sent the request. Safe methods (GET, HEAD, OPTIONS,
// TRACE) that are not WebSocket upgrades change nothing and are never refused; every other
// request goes through isOtherOriginBrowserWrite. A request is a WebSocket upgrade by the same
// check the upgrader applies (Connection and Upgrade token lists, case-insensitive), so every
// handshake the upgrader accepts gets the upgrade rule.
func isCookieSessionOtherOrigin(ctx *fasthttp.RequestCtx, allowedOrigins []string) bool {
	if !isCookieSessionOriginChecked(ctx) {
		return false
	}
	return isOtherOriginBrowserWrite(ctx, allowedOrigins, ws.FastHTTPIsWebSocketUpgrade(ctx) && ctx.IsGet())
}

// isOtherOriginBrowserWrite reports whether a request that changes state on the strength of a
// browser cookie came from a page other than the dashboard. A route that writes state on a GET
// (such as starting an MCP sign-in, which binds the browser) calls it directly. getUpgrade is
// true only for a GET WebSocket upgrade. The rules, in order:
//
//  1. Origin "null" (sandboxed frames, opaque redirects) is refused.
//  2. Sec-Fetch-Site "same-origin" is allowed, including behind a dev proxy that rewrote Host.
//  3. Any other Origin is allowed only when it is the gateway's own origin or an exact
//     allowed_origins entry. The bare "*" and wildcard patterns name no origin, and localhost
//     gets no blanket trust.
//  4. No Origin and no Sec-Fetch-Site is a non-browser client and is allowed.
//  5. No Origin with Sec-Fetch-Site "none" (a user-initiated navigation) is allowed only for a
//     GET upgrade.
//  6. No Origin with any other Sec-Fetch-Site value is refused.
//
// Time is O(len(allowedOrigins)) string compares plus O(len(Origin)+len(Host)). It allocates
// nothing for any Origin or Host length: both header values are viewed as strings in place.
func isOtherOriginBrowserWrite(ctx *fasthttp.RequestCtx, allowedOrigins []string, getUpgrade bool) bool {
	origin := ctx.Request.Header.Peek("Origin")
	if string(origin) == "null" {
		return true
	}
	site := ctx.Request.Header.Peek("Sec-Fetch-Site")
	if string(site) == "same-origin" {
		return false
	}
	if len(origin) > 0 {
		// The header buffer outlives this call and nothing below keeps the string.
		originStr := unsafe.String(unsafe.SliceData(origin), len(origin))
		return !slices.Contains(allowedOrigins, originStr) && !isOwnOrigin(ctx, originStr)
	}
	switch string(site) {
	case "":
		return false
	case "none":
		return !getUpgrade
	default:
		return true
	}
}

// setupSessionOriginCheckedKey marks a request that SetupLockMiddleware let through on the setup
// session cookie after the browser-origin check judged it (a state-changing request or a WebSocket
// upgrade). It is separate from BifrostContextKeySetupTokenAuthenticated, which the setup token
// header sets too and which says nothing about the request's origin.
const setupSessionOriginCheckedKey = schemas.BifrostContextKey("bf-setup-session-origin-checked")

// isCookieSessionOriginChecked reports whether isCookieSessionOtherOrigin judges ctx by its origin
// headers rather than letting it through as a safe method: true for a WebSocket upgrade and for
// every method other than GET, HEAD, OPTIONS and TRACE.
func isCookieSessionOriginChecked(ctx *fasthttp.RequestCtx) bool {
	return ws.FastHTTPIsWebSocketUpgrade(ctx) || !(ctx.IsGet() || ctx.IsHead() || ctx.IsOptions() || ctx.IsTrace())
}

// setupSessionOriginChecked reports whether SetupLockMiddleware already accepted ctx's origin for
// the setup session cookie. The open management API filter then has nothing to add: the cookie
// check accepts Sec-Fetch-Site "same-origin", which a reverse proxy that rewrites Host leaves
// intact, and is otherwise stricter (an exact allowed_origins entry or the gateway's own origin).
func setupSessionOriginChecked(ctx *fasthttp.RequestCtx) bool {
	checked, _ := ctx.UserValue(setupSessionOriginCheckedKey).(bool)
	return checked
}

// refuseCookieSessionOtherOrigin writes a 403 with message and returns true when
// isCookieSessionOtherOrigin refuses the request. message is cookieSessionOtherOriginMessage or
// setupSessionOtherOriginMessage, for the cookie that granted access. Call it only where a session
// cookie is what granted access, never for a request that carries its own credential
// (Authorization, a virtual key, the setup token header, a WebSocket ticket).
func refuseCookieSessionOtherOrigin(ctx *fasthttp.RequestCtx, allowedOrigins []string, message string) bool {
	if !isCookieSessionOtherOrigin(ctx, allowedOrigins) {
		return false
	}
	SendError(ctx, fasthttp.StatusForbidden, message)
	return true
}

// allowedOriginsSnapshot returns the client_config.allowed_origins the middleware last saw.
func (m *AuthMiddleware) allowedOriginsSnapshot() []string {
	if stored := m.allowedOrigins.Load(); stored != nil {
		return *stored
	}
	return nil
}

// RefuseCrossOriginOnOpenInference applies to inference routes the rule the management API and
// /mcp already follow while no credential is required. With enforce_auth_on_inference off the
// gateway answers anyone who can route to it, on the assumption that network position is the
// control. A web page open in a browser on that network has the same position, and the default
// allowed_origins of "*" would let any site call the gateway, and through it any auto-executed
// tool, from the visitor's browser. So while no credential is required, a request carrying an
// Origin header reaches an inference route only from the gateway's own origin (the bundled
// dashboard), a localhost origin, or an origin the operator listed by name; the bare "*" does
// not count.
//
// Requests without an Origin (SDKs, CLIs, servers) are unaffected, and so is every deployment
// that requires a credential: there allowed_origins applies exactly as configured. The settings
// are read per request, so a change takes effect without a restart.
func RefuseCrossOriginOnOpenInference(config *lib.Config) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			origin := string(ctx.Request.Header.Peek("Origin"))
			if origin == "" || config == nil {
				next(ctx)
				return
			}
			settings := config.ClientSettings()
			if settings.EnforceAuthOnInference || originExplicitlyAllowed(origin, settings.AllowedOrigins) || isOwnOrigin(ctx, origin) {
				next(ctx)
				return
			}
			SendError(ctx, fasthttp.StatusForbidden, fmt.Sprintf("Requests from origin %q are refused while enforce_auth_on_inference is off; require authentication on inference, or list the origin explicitly in client_config.allowed_origins (localhost origins are always allowed).", origin))
		}
	}
}

// UpdateTempTokenAuthEnabled updates whether scoped temp-token fallback auth is accepted.
func (m *AuthMiddleware) UpdateTempTokenAuthEnabled(enabled bool) {
	m.tempTokensEnabled.Store(enabled)
}

// 401 codes for the temp-token fallback. Only sent to a caller that presented a
// token, so other routes leak nothing about this instance's config.
const (
	TempTokenAuthDisabledCode = "temp_token_auth_disabled"
	TempTokenRejectedCode     = "temp_token_rejected"
)

// tryTempTokenOrUnauthorized is the last-resort auth path: a request that
// failed every conventional credential check (no Authorization header, no
// valid cookie) is given one more chance to present an X-Bifrost-Temp-Token
// header that authorizes the specific (method, path) being requested. On
// success the validated scope and resource_id are attached to ctx for
// handler-side defense-in-depth checks, and the next handler runs. On
// failure (no header, expired, route-mismatch, etc.) a 401 is written, carrying
// one of the codes above when a token was presented.
//
// Temp-token validation is intentionally *not* attempted when an
// Authorization header or a valid session cookie is present: those paths have
// their own success/failure semantics and silently rescuing a bad password
// with a temp token would be surprising. That includes a valid session cookie
// on a request the cookie-origin check refuses: it answers 403 and the temp
// token is not tried.
func (m *AuthMiddleware) tryTempTokenOrUnauthorized(ctx *fasthttp.RequestCtx, next fasthttp.RequestHandler) {
	token := ""
	if m.tempTokensService != nil {
		token = string(ctx.Request.Header.Peek("X-Bifrost-Temp-Token"))
	}
	if token == "" {
		SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
		return
	}
	if !m.tempTokensEnabled.Load() {
		sendUnauthorizedWithCode(ctx, TempTokenAuthDisabledCode, "temp token auth is disabled on this instance")
		return
	}
	// Scope authorization must use the same raw path as router dispatch.
	// A normalized path can name an allowed flow while the router selects
	// a protected management handler through an encoded path parameter.
	validated, err := m.tempTokensService.Validate(ctx, token, string(ctx.Method()), string(ctx.Request.URI().PathOriginal()))
	if err == nil && validated != nil {
		ctx.SetUserValue(schemas.BifrostContextKeyTempTokenScope, validated.Scope)
		ctx.SetUserValue(schemas.BifrostContextKeyTempTokenResourceID, validated.ResourceID)
		next(ctx)
		return
	}
	// Expired, unknown and out-of-scope are one answer to the caller.
	sendUnauthorizedWithCode(ctx, TempTokenRejectedCode, "Unauthorized")
}

// sendUnauthorizedWithCode writes a 401 carrying a machine-readable code.
func sendUnauthorizedWithCode(ctx *fasthttp.RequestCtx, code, message string) {
	status := fasthttp.StatusUnauthorized
	SendBifrostError(ctx, &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     &status,
		Error: &schemas.ErrorField{
			Code:    &code,
			Message: message,
		},
	})
}

// InferenceMiddleware is for inference requests (including MCP routes). It always
// passes the request through — inference authentication is owned entirely by the
// governance plugin, not by this dashboard-auth middleware.
//
// Governance runs downstream on every inference request type (via RunLLMPreHooks) and
// is the authoritative virtual-key validator: it rejects missing/unknown/revoked keys
// and enforces whether a VK is mandatory (driven by ClientConfig.EnforceAuthOnInference).
// In OSS it is loaded unconditionally and cannot be disabled, so delegating to it never
// leaves inference ungated. Keeping admin-password checks out of this path is deliberate:
// gating inference on dashboard credentials would reject virtual-key callers, since a VK
// is not an admin/session credential. Admin-password auth therefore stays exclusive to
// dashboard/API routes (APIMiddleware) and is never required for inference.
func (m *AuthMiddleware) InferenceMiddleware() schemas.BifrostHTTPMiddleware {
	return m.middleware(func(authConfig *configstore.AuthConfig, url string) bool {
		return true
	}, true)
}

// apiSystemWhitelistedRoutes are exact API paths that never require a credential.
var apiSystemWhitelistedRoutes = []string{
	"/api/session/is-auth-enabled",
	"/api/session/login",
	// Idempotent: the handler clears the cookie and returns 200 whether or
	// not a session token is present, so a repeat logout must not 401 here.
	"/api/session/logout",
	"/api/oauth/callback",
	// Client ID Metadata Document
	"/api/oauth/client-metadata.json",
	"/health",
	"/login",
	"/favicon.ico",
	"/assets/*",
	"/api/scim/oauth/config",
	"/api/scim/oauth/callback",
	"/api/scim/oauth/refresh",
	"/api/scim/oauth/logout",
	"/health",
	"/api/version",
}

// apiWhitelistedPrefixes are API path prefixes that never require a credential.
var apiWhitelistedPrefixes = []string{
	// "/api/oauth/callback" is also in apiSystemWhitelistedRoutes above as an
	// exact match — that's the only OAuth route that must be public (it's
	// hit by the browser after the upstream provider redirects back, with
	// no cookie context). DO NOT add a broad "/api/oauth" prefix here:
	// it would whitelist /api/oauth/per-user/* (auth-via-temp-token) and
	// /api/oauth/config/* (admin-only) and bypass the temp-token fallback
	// in tryTempTokenOrUnauthorized.
	// Trailing slash is required: the dev routes live under "/api/dev/pprof".
	// A bare "/api/dev" prefix also matches "/api/devices" (and any other
	// "/api/dev*" route), which would silently bypass auth on those routes.
	"/api/dev/",
	// Skills serving endpoints are public — marketplace URLs cannot carry
	// credentials securely. Management endpoints under /api/skills (without
	// /serve/) remain authenticated.
	"/api/skills/serve/",
	// OAuth2 discovery endpoints (RFC 8414 AS metadata, RFC 9728 protected
	// resource metadata, RFC 7517 JWKS) must be reachable without auth so
	// clients can bootstrap the flow. Each handler still gates availability
	// behind discoveryEnabled() and serves 404 when OAuth mode is off.
	"/.well-known/",
}

// isAPIRouteWhitelisted reports whether url (the raw PathOriginal) is a public API route:
// a system route, a system prefix, or an operator-configured whitelisted route. Shared by
// APIMiddleware and SetupLockMiddleware so both agree on what never needs a credential.
func (m *AuthMiddleware) isAPIRouteWhitelisted(url string) bool {
	var configuredRoutes []string
	if stored := m.whitelistedRoutes.Load(); stored != nil {
		configuredRoutes = *stored
	}
	return isAPIRouteWhitelistedAmong(url, configuredRoutes)
}

// isAPIRouteWhitelistedAmong is isAPIRouteWhitelisted with the operator-configured routes passed
// in, for the no-config-store path that has no AuthMiddleware holding them.
func isAPIRouteWhitelistedAmong(url string, configuredRoutes []string) bool {
	if slices.Contains(apiSystemWhitelistedRoutes, url) ||
		slices.IndexFunc(apiWhitelistedPrefixes, func(prefix string) bool {
			return strings.HasPrefix(url, prefix)
		}) != -1 {
		return true
	}
	return slices.Contains(configuredRoutes, url) || slices.IndexFunc(configuredRoutes, func(route string) bool {
		if before, ok := strings.CutSuffix(route, "*"); ok {
			return strings.HasPrefix(url, before)
		}
		return false
	}) != -1
}

// APIMiddleware is for API requests if authConfig is set, it will verify authentication based on the request type.
// Three authentication methods are supported:
//   - Basic auth: Uses username + password validation (no session tracking). Used for inference API calls.
//   - Bearer token: Uses session validation via validateSession(). Used for dashboard calls.
//   - WebSocket: Uses session validation via validateSession() with token from query parameters.
//
// Basic auth may be acceptable for limited use cases, while Bearer and WebSocket flows provide
// session-based authentication suitable for production environments.
func (m *AuthMiddleware) APIMiddleware() schemas.BifrostHTTPMiddleware {
	return m.middleware(func(authConfig *configstore.AuthConfig, url string) bool {
		return m.isAPIRouteWhitelisted(url)
	}, false)
}

// SetupTokenHeader carries the operator-configured setup token (config.json setup_token
// or BIFROST_SETUP_TOKEN) on API calls made while dashboard auth is not active.
const SetupTokenHeader = "X-Bifrost-Setup-Token"

// SetupSessionCookie is the HttpOnly cookie the dashboard holds in place of the setup
// token. POST /api/session/setup trades the token for it once; the browser then sends it on
// every call (including reloads and WebSocket upgrades) and no script can read it.
const SetupSessionCookie = "bifrost_setup_session"

// SetupSessionTTL bounds how long a setup session cookie stays valid.
const SetupSessionTTL = 12 * time.Hour

const setupSessionVersion = "v1"

// setupSessionKey derives the HMAC key for setup session cookies from the configured setup
// token. Every node configured with the same token verifies the same cookies, and changing
// the token invalidates every cookie issued under the old one.
func setupSessionKey(token string) []byte {
	sum := sha256.Sum256([]byte("bifrost-setup-session:" + token))
	return sum[:]
}

func signSetupSession(key []byte, payload string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// IssueSetupSession mints a setup session cookie value: "v1.<expiry>.<nonce>.<hmac>". It
// carries no part of the token, only an expiry and a random nonce, signed with a key
// derived from the token. It fails when no setup token is configured.
func (m *AuthMiddleware) IssueSetupSession(now time.Time) (string, time.Time, error) {
	current := m.setupToken.Load()
	if current == nil {
		return "", time.Time{}, fmt.Errorf("no setup token is configured")
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", time.Time{}, err
	}
	expires := now.Add(SetupSessionTTL)
	payload := fmt.Sprintf("%s.%d.%s", setupSessionVersion, expires.Unix(), hex.EncodeToString(nonce))
	return payload + "." + signSetupSession(setupSessionKey(*current), payload), expires, nil
}

// validSetupSession reports whether value is an unexpired setup session cookie signed under
// the currently configured setup token.
func (m *AuthMiddleware) validSetupSession(value string, now time.Time) bool {
	current := m.setupToken.Load()
	if current == nil || value == "" {
		return false
	}
	idx := strings.LastIndexByte(value, '.')
	if idx <= 0 {
		return false
	}
	payload, sig := value[:idx], value[idx+1:]
	parts := strings.Split(payload, ".")
	if len(parts) != 3 || parts[0] != setupSessionVersion {
		return false
	}
	expiry, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || !now.Before(time.Unix(expiry, 0)) {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(signSetupSession(setupSessionKey(*current), payload)))
}

// IsDashboardAuthActive reports whether an admin account exists and dashboard auth is on.
func (m *AuthMiddleware) IsDashboardAuthActive() bool {
	authConfig := m.authConfig.Load()
	return authConfig != nil && authConfig.IsEnabled
}

// HasSetupToken reports whether the operator configured a setup token.
func (m *AuthMiddleware) HasSetupToken() bool {
	return m.setupToken.Load() != nil
}

// SetupLockMiddleware locks the OSS admin API while dashboard auth is not active (no admin
// account, or an admin account with auth disabled). In that state every non-public /api call
// must carry the operator's setup token in SetupTokenHeader, or the setup session cookie the
// dashboard got for it (POST /api/session/setup); with either, the request runs as the admin. Once dashboard auth is enabled this middleware is a no-op and APIMiddleware's normal
// session/Basic auth applies, so the setup token stops working.
//
// It must run before APIMiddleware, whose auth-off branch lets every request through. It is
// registered by the OSS server only: enterprise builds its own chain around APIMiddleware and
// never installs this gate.
func (m *AuthMiddleware) SetupLockMiddleware() schemas.BifrostHTTPMiddleware {
	if !m.IsDashboardAuthActive() {
		logger.Warn("================================================================")
		if m.authConfig.Load() == nil {
			logger.Warn("No admin account is configured for this Bifrost instance yet.")
		} else {
			logger.Warn("Dashboard auth is disabled for this Bifrost instance.")
		}
		if m.HasSetupToken() {
			logger.Warn("The /api surface is locked until dashboard auth is enabled. Open")
			logger.Warn("the dashboard and enter the setup token, or send it in the")
			logger.Warn("%s header.", SetupTokenHeader)
		} else {
			logger.Warn("The /api surface is locked and no setup token is configured. Set")
			logger.Warn("setup_token in config.json (or the BIFROST_SETUP_TOKEN environment")
			logger.Warn("variable) and restart to finish setup.")
		}
		logger.Warn("================================================================")
	}
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			if m.IsDashboardAuthActive() {
				next(ctx)
				return
			}
			if isAPIKeyAuth, ok := ctx.UserValue(schemas.IsAPIKeyAuthContextKey).(bool); ok && isAPIKeyAuth {
				next(ctx)
				return
			}
			// Raw path, for the same router-congruence reason as middleware().
			if m.isAPIRouteWhitelisted(string(ctx.Request.URI().PathOriginal())) {
				next(ctx)
				return
			}
			if m.setupToken.Load() == nil {
				SendError(ctx, fasthttp.StatusForbidden, "dashboard auth is not configured and no setup token is set; set setup_token in config.json (or the BIFROST_SETUP_TOKEN env var) and restart Bifrost")
				return
			}
			// An explicit header wins: API clients send it, and a wrong one is a 403 even if
			// a setup session cookie is also present.
			if token := string(ctx.Request.Header.Peek(SetupTokenHeader)); token != "" {
				if !m.CheckConfiguredSetupToken(token) {
					SendError(ctx, fasthttp.StatusForbidden, "invalid setup token")
					return
				}
				ctx.SetUserValue(schemas.BifrostContextKeySetupTokenAuthenticated, true)
				next(ctx)
				return
			}
			// The dashboard holds an HttpOnly setup session cookie instead of the token.
			// Browsers send it on WebSocket upgrades too, so no ticket is needed.
			if m.validSetupSession(string(ctx.Request.Header.Cookie(SetupSessionCookie)), time.Now()) {
				if refuseCookieSessionOtherOrigin(ctx, m.allowedOriginsSnapshot(), setupSessionOtherOriginMessage) {
					return
				}
				if isCookieSessionOriginChecked(ctx) {
					ctx.SetUserValue(setupSessionOriginCheckedKey, true)
				}
				ctx.SetUserValue(schemas.BifrostContextKeySetupTokenAuthenticated, true)
				next(ctx)
				return
			}
			SendError(ctx, fasthttp.StatusUnauthorized, fmt.Sprintf("dashboard auth is not configured; send the setup token in the %s header", SetupTokenHeader))
		}
	}
}

// middleware is the core authentication middleware that checks if the request should be authenticated or not.
func (m *AuthMiddleware) middleware(shouldSkip func(*configstore.AuthConfig, string) bool, allowVirtualKeyAuth bool) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			// We will first check if its API key auth
			// If yes; we will skip this middleware
			if isAPIKeyAuth, ok := ctx.UserValue(schemas.IsAPIKeyAuthContextKey).(bool); ok && isAPIKeyAuth {
				next(ctx)
				return
			}
			authConfig := m.authConfig.Load()
			// Match the whitelist against the RAW request path (PathOriginal); see the comment below.
			url := string(ctx.Request.URI().PathOriginal())
			if authConfig == nil || !authConfig.IsEnabled {
				// logger.Debug("auth middleware is disabled because auth config is not present or not enabled")
				// The open management API is still not a cross-origin one: a browser
				// page from an unlisted origin is refused, while whitelisted routes
				// (health, login, assets) and inference routes keep today's behaviour.
				if !allowVirtualKeyAuth && !shouldSkip(authConfig, url) && !setupSessionOriginChecked(ctx) && m.refuseCrossOriginWhileAuthDisabled(ctx) {
					return
				}
				ctx.SetUserValue(schemas.BifrostContextKeySessionToken, "")
				// Mark as local admin so downstream RBAC bypasses cleanly when
				// auth is fully disabled; otherwise RBAC 401s and the UI enters
				// a logout/login redirect loop.
				ctx.SetUserValue(schemas.IsLocalAdminContextKey, true)
				// Distinct from IsLocalAdminContextKey (which is also true for genuinely
				// authenticated sessions): this specifically marks "no credential was
				// checked at all" so handlers gating especially dangerous capabilities
				// (e.g. native plugin/subprocess loading) can require real authentication
				// even while the rest of the API is intentionally left open.
				// A request the OSS setup-lock gate already authenticated with the
				// setup token did pass a credential check, so it is not a bypass.
				if setupAuthed, _ := ctx.UserValue(schemas.BifrostContextKeySetupTokenAuthenticated).(bool); !setupAuthed {
					ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
				}
				next(ctx)
				return
			}
			// Match the whitelist against the RAW request path (PathOriginal), not the
			// decoded/normalized ctx.Path(). fasthttp/router dispatches routes by matching
			// PathOriginal() directly against registered patterns (it never decodes %2F or
			// collapses ".." before route selection - see router.Handler), so an encoded
			// traversal like "/api/providers/..%2Fskills%2Fserve%2Fx" is ONE opaque segment
			// to the router (matching the protected "/api/providers/{provider}" route) but
			// decodes+normalizes to "/api/skills/serve/x" via ctx.Path() - a whitelisted
			// prefix. Matching on ctx.Path() here let that request sail through unauthenticated
			// while the router dispatched it to a protected, parameterized admin handler.
			// Using the same raw string the router uses keeps this decision congruent with
			// router dispatch for every route, not just the specific one in a given PoC.
			// We skip authorization for the login route
			if shouldSkip(authConfig, url) {
				// No credential was checked, so handlers that gate on genuine auth
				// must not mistake a whitelisted request for an authenticated admin.
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
				next(ctx)
				return
			}
			if isRealtimeTransportEndpoint(url) {
				next(ctx)
				return
			}
			if allowVirtualKeyAuth && hasVirtualKeyCredential(ctx) {
				next(ctx)
				return
			}
			// If inference is disabled, we skip authorization
			// Get the authorization header
			authorization := string(ctx.Request.Header.Peek("Authorization"))
			if authorization == "" {
				if ws.FastHTTPIsWebSocketUpgrade(ctx) {
					path := url
					if isInferenceWSEndpoint(path) {
						// Inference WS endpoints (/v1/responses, /v1/realtime) use the same
						// auth as HTTP inference: Bearer/Basic headers or governance VK validation.
						// If no Authorization header, fall through to return 401 below
						// (or the shouldSkip check above already passed them through).
					} else {
						// Prefer short-lived ticket-based auth (from POST /api/session/ws-ticket)
						ticket := string(ctx.Request.URI().QueryArgs().Peek("ticket"))
						if ticket != "" && m.wsTicketStore != nil {
							sessionToken := m.wsTicketStore.Consume(ticket)
							if sessionToken != "" && validateSession(ctx, m.store, sessionToken) {
								ctx.SetUserValue(schemas.BifrostContextKeySessionToken, sessionToken)
								next(ctx)
								return
							}
							SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
							return
						}
						// Fallback: legacy ?token= param (for backward compatibility)
						token := string(ctx.Request.URI().QueryArgs().Peek("token"))
						if token != "" {
							if validateSession(ctx, m.store, token) {
								ctx.SetUserValue(schemas.BifrostContextKeySessionToken, token)
								next(ctx)
								return
							}
							SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
							return
						}
						// Fallback: cookie-based WS auth
						cookieToken := string(ctx.Request.Header.Cookie("token"))
						if cookieToken != "" && validateSession(ctx, m.store, cookieToken) {
							if refuseCookieSessionOtherOrigin(ctx, m.allowedOriginsSnapshot(), cookieSessionOtherOriginMessage) {
								return
							}
							ctx.SetUserValue(schemas.BifrostContextKeySessionToken, cookieToken)
							next(ctx)
							return
						}
						SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
						return
					}
				}
				// Cookie-based auth fallback: if no Authorization header, check for the HTTPOnly session cookie.
				// This supports the dashboard which relies on cookies instead of localStorage tokens.
				cookieToken := string(ctx.Request.Header.Cookie("token"))
				if cookieToken != "" && validateSession(ctx, m.store, cookieToken) {
					if refuseCookieSessionOtherOrigin(ctx, m.allowedOriginsSnapshot(), cookieSessionOtherOriginMessage) {
						return
					}
					ctx.SetUserValue(schemas.BifrostContextKeySessionToken, cookieToken)
					ctx.SetUserValue(schemas.IsLocalAdminContextKey, true)
					next(ctx)
					return
				}
				// Last-resort: a scoped temp token (e.g. for the MCP per-user
				// OAuth auth page accessed by a non-admin browser) can rescue
				// this request when it targets a route the token authorizes.
				m.tryTempTokenOrUnauthorized(ctx, next)
				return
			}
			// Split the authorization header into the scheme and the token
			scheme, token, ok := strings.Cut(authorization, " ")
			if !ok {
				SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
				return
			}
			// Checking basic auth for inference calls
			if scheme == "Basic" {
				// Decode the base64 token
				decodedBytes, err := base64.StdEncoding.DecodeString(token)
				if err != nil {
					SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
					return
				}
				// Split the decoded token into the username and password
				username, password, ok := strings.Cut(string(decodedBytes), ":")
				if !ok {
					SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
					return
				}
				// Verify the username and password
				if authConfig.AdminUserName == nil || username != authConfig.AdminUserName.GetValue() {
					SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
					return
				}
				if authConfig.AdminPassword == nil {
					SendError(ctx, fasthttp.StatusInternalServerError, "Authentication not properly configured")
					return
				}
				compare, err := encrypt.CompareHash(authConfig.AdminPassword.GetValue(), password)
				if err != nil {
					SendError(ctx, fasthttp.StatusInternalServerError, "Internal Server Error")
					return
				}
				if !compare {
					SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
					return
				}
				// Basic authenticates the caller but does not mark the local admin: admin-only
				// handlers need a session or the Bearer-encoded credentials.
				next(ctx)
				return
			}
			// Checking bearer auth for dashboard calls
			if scheme == "Bearer" {
				// We are checking for API keys first; it it seems like a valid Bifrost API key

				// Verify the session
				if !validateSession(ctx, m.store, token) {
					// Here we will check if its the base64 of username:password
					// This is for backward compatibility with the old auth system
					decodedBytes, err := base64.StdEncoding.DecodeString(token)
					if err != nil {
						SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
						return
					}
					username, password, ok := strings.Cut(string(decodedBytes), ":")
					if !ok {
						SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
						return
					}
					// Verify the username and password
					if authConfig.AdminUserName == nil || username != authConfig.AdminUserName.GetValue() {
						SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
						return
					}
					if authConfig.AdminPassword == nil {
						SendError(ctx, fasthttp.StatusInternalServerError, "Authentication not properly configured")
						return
					}
					compare, err := encrypt.CompareHash(authConfig.AdminPassword.GetValue(), password)
					if err != nil {
						SendError(ctx, fasthttp.StatusInternalServerError, "Internal Server Error")
						return
					}
					if !compare {
						SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
						return
					}
					// Mark as local admin for RBAC bypass
					ctx.SetUserValue(schemas.IsLocalAdminContextKey, true)
					// Continue with the next handler
					next(ctx)
					return
				}
				// setting up session in the request
				ctx.SetUserValue(schemas.BifrostContextKeySessionToken, token)
				ctx.SetUserValue(schemas.IsLocalAdminContextKey, true)
				// Continue with the next handler
				next(ctx)
				return
			}
			SendError(ctx, fasthttp.StatusUnauthorized, "Unauthorized")
		}
	}
}

// TracingMiddleware creates distributed traces for requests and forwards completed traces
// to observability plugins after the response has been written.
//
// The middleware:
// 1. Extracts parent trace ID from incoming W3C traceparent header (if present)
// 2. Creates a new trace in the store (only the lightweight trace ID is stored in context)
// 3. Calls the next handler to process the request
// 4. After response is written, asynchronously completes the trace and forwards it to observability plugins
//
// This middleware should be placed early in the middleware chain to capture the full request lifecycle.
type TracingMiddleware struct {
	tracer atomic.Pointer[tracing.Tracer]
}

// collectDimensionHeaders gathers x-bf-dim-* request headers into a map keyed by
// the bare dimension name. TracingMiddleware runs before ConvertToBifrostContext,
// so it reads the headers directly rather than BifrostContextKeyDimensions.
func collectDimensionHeaders(ctx *fasthttp.RequestCtx) map[string]string {
	if ctx == nil {
		return nil
	}
	var dims map[string]string
	ctx.Request.Header.All()(func(key, value []byte) bool {
		keyStr := strings.ToLower(string(key))
		if labelName, ok := strings.CutPrefix(keyStr, "x-bf-dim-"); ok && labelName != "" {
			if dims == nil {
				dims = make(map[string]string)
			}
			dims[labelName] = string(value)
		}
		return true
	})
	return dims
}

// NewTracingMiddleware creates a new tracing middleware
func NewTracingMiddleware(tracer *tracing.Tracer) *TracingMiddleware {
	tm := &TracingMiddleware{
		tracer: atomic.Pointer[tracing.Tracer]{},
	}
	tm.tracer.Store(tracer)
	return tm
}

// SetObservabilityPlugins sets the observability plugins for the tracing middleware.
// limits is keyed by plugin name; see tracing.Tracer.SetObservabilityPlugins.
func (m *TracingMiddleware) SetObservabilityPlugins(obsPlugins []schemas.ObservabilityPlugin, limits map[string]schemas.ObservabilityLimits) {
	if tracer := m.tracer.Load(); tracer != nil {
		tracer.SetObservabilityPlugins(obsPlugins, limits)
	}
}

// SetTracer sets the tracer for the tracing middleware
func (m *TracingMiddleware) SetTracer(tracer *tracing.Tracer) {
	m.tracer.Store(tracer)
}

// Middleware returns the middleware function that creates distributed traces for requests and forwards completed traces
// Anything outside the semconv set maps to _OTHER so a junk method cannot inflate cardinality.
var knownHTTPMethods = map[string]struct{}{
	"CONNECT": {}, "DELETE": {}, "GET": {}, "HEAD": {}, "OPTIONS": {},
	"PATCH": {}, "POST": {}, "PUT": {}, "TRACE": {},
}

// Returns the semconv method, plus the original when it is not a known one.
func normalizeHTTPMethod(method string) (string, string) {
	if _, ok := knownHTTPMethods[method]; ok {
		return method, ""
	}
	return "_OTHER", method
}

func (m *TracingMiddleware) Middleware() schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			// Pin the tracer for the lifetime of this request so that a concurrent
			// SetTracer() swap cannot split a trace across two instances.
			tracer := m.tracer.Load()
			if tracer == nil {
				next(ctx)
				return
			}
			requestID := string(ctx.Request.Header.Peek("x-request-id"))
			if requestID == "" {
				requestID = uuid.New().String()
				// Injecting this back to be picked up by the next middleware
				ctx.Request.Header.Set("x-request-id", requestID)
			}
			// Extract trace ID from W3C traceparent header (if present)
			// This is the 32-char trace ID that links all spans in a distributed trace
			inheritedTraceID := tracing.ExtractParentID(&ctx.Request.Header)
			// Create trace in store - the returned value is a per-request store key,
			// not necessarily the W3C trace ID (concurrent requests may share an
			// inherited trace ID, so the store keys them uniquely).
			traceID := tracer.CreateTrace(inheritedTraceID, requestID)
			// Surface correlation IDs back to the caller so a request can be pivoted
			// into its logs (Loki) and trace (Tempo) in Grafana and similar stacks.
			// The header must carry the W3C trace ID (that is what Tempo indexes),
			// which equals the store key only when no traceparent was inherited.
			headerTraceID := inheritedTraceID
			if headerTraceID == "" {
				headerTraceID = traceID
			}
			// x-bifrost-request-id is the one to read: a provider that answers with its own
			// x-request-id replaces the deprecated header, which is kept for compatibility.
			ctx.Response.Header.Set(lib.HeaderBifrostRequestID, requestID)
			ctx.Response.Header.Set(lib.HeaderRequestID, requestID)
			ctx.Response.Header.Set(lib.HeaderBifrostTraceID, headerTraceID)
			// Store dimensions and session ID at the trace level (not as span
			// attributes) so connectors like BigQuery can export them without
			// changing the OTEL/Datadog span payloads.
			dimensions := collectDimensionHeaders(ctx)
			if len(dimensions) > 0 {
				// Hand the trace its own copy — connectors read the attribute
				// asynchronously and must never observe later mutations.
				tracer.SetTraceAttribute(traceID, schemas.TraceAttrDimensions, maps.Clone(dimensions))
			}
			// Resolved rather than peeked: this middleware runs before context
			// conversion, so it repeats the same x-bf-session-id-then-harness-header
			// lookup ConvertToBifrostContext does. Both read the same headers with
			// the same priority list, so key stickiness and session.id agree.
			if sessionID := lib.ResolveSessionIDFromRequest(&ctx.Request.Header); sessionID != "" {
				tracer.SetTraceAttribute(traceID, schemas.TraceAttrSessionID, sessionID)
			}
			// Only trace ID goes into context (lightweight, no bloat)
			ctx.SetUserValue(schemas.BifrostContextKeyTraceID, traceID)
			// Also expose the W3C trace ID (the value in the x-bifrost-trace-id
			// response header) so plugins that forward correlation IDs to external
			// services advertise what Tempo indexes, not the internal store handle.
			ctx.SetUserValue(schemas.BifrostContextKeyExportTraceID, headerTraceID)
			// Extract parent span ID from W3C traceparent header (if present)
			// This is the 16-char span ID from the upstream service that should be
			// set as the ParentID of our root span for proper trace linking in Datadog/etc.
			parentSpanID := tracing.ExtractTraceParentSpanID(&ctx.Request.Header)
			if parentSpanID != "" {
				ctx.SetUserValue(schemas.BifrostContextKeyParentSpanID, parentSpanID)
				// Vendor trace state, for connectors that rebuild the parent context. Only
				// alongside a parent span ID, since there is nothing to parent to without one.
				if traceState := tracing.ExtractTraceState(&ctx.Request.Header); traceState != "" {
					tracer.SetTraceAttribute(traceID, schemas.TraceAttrTraceState, traceState)
				}
			}
			// Store a trace completion callback for streaming handlers to use.
			// Accepts transport plugin logs as a parameter so it never reads from
			// ctx.UserValue — ctx may be recycled by the time this runs in a goroutine.
			ctx.SetUserValue(schemas.BifrostContextKeyTraceCompleter, func(transportLogs []schemas.PluginLogEntry) {
				if len(transportLogs) > 0 {
					tracer.AttachPluginLogs(traceID, transportLogs)
				}
				// End the root HTTP span now that the stream has fully drained, so its
				// latency covers the entire streamed response. For deferred (streaming)
				// requests the TracingMiddleware defer below intentionally leaves the root
				// span open; ending it here keeps the parent from closing before its child
				// llm.call span (which is ended by completeDeferredSpan on the final chunk).
				// Status is always Ok: deferral is only set after the stream was set up with
				// HTTP 200, and mid-stream failures surface as SSE error frames / on the
				// llm.call span, not as an HTTP error on the root.
				if rootHandle := tracer.GetSpanHandleByID(traceID, nil); rootHandle != nil {
					tracer.EndSpan(rootHandle, schemas.SpanStatusOk, "")
				}
				tracer.CompleteAndFlushTrace(traceID)
				// Guaranteed end-of-stream backstop: force-reap the stream accumulator
				// now that the stream has fully drained and the trace is flushed. This
				// covers streams that ended without a clean terminal chunk (client abort,
				// broken SSE write, or a multi-plugin refcount imbalance), which would
				// otherwise leak their accumulated (deep-copied) chunks until the TTL
				// sweep. Safe after CompleteAndFlushTrace: span completion reads the
				// separately stored accumulated response, not the live accumulator.
				tracer.ForceCleanupStreamAccumulator(traceID)
			})
			// Create root span for the HTTP request
			spanCtx, rootSpan := tracer.StartSpan(ctx, string(ctx.URI().Path()), schemas.SpanKindHTTPRequest)
			if rootSpan != nil {
				for name, value := range dimensions {
					// "path" and "method" stay reserved for the standard http.* attributes.
					if name != "path" && name != "method" {
						tracer.SetAttribute(rootSpan, name, value)
					}
				}
				rawMethod := string(ctx.Method())
				userAgent := string(ctx.Request.Header.UserAgent())
				path := string(ctx.URI().Path())
				// The query string is dropped, not redacted: it can carry session
				// credentials and nothing downstream needs it.
				scheme := "http"
				if lib.RequestIsHTTPS(ctx) {
					scheme = "https"
				}
				method, originalMethod := normalizeHTTPMethod(rawMethod)
				tracer.SetAttribute(rootSpan, "http.request.method", method)
				if originalMethod != "" {
					tracer.SetAttribute(rootSpan, "http.request.method_original", originalMethod)
				}
				tracer.SetAttribute(rootSpan, "url.scheme", scheme)
				tracer.SetAttribute(rootSpan, "url.path", path)
				tracer.SetAttribute(rootSpan, "user_agent.original", userAgent)
				// Deprecated equivalents, kept so existing dashboards keep working.
				tracer.SetAttribute(rootSpan, "http.method", rawMethod)
				tracer.SetAttribute(rootSpan, "http.url", path)
				tracer.SetAttribute(rootSpan, "http.user_agent", userAgent)
				// Set root span ID in context for child span creation
				if spanID, ok := spanCtx.Value(schemas.BifrostContextKeySpanID).(string); ok {
					ctx.SetUserValue(schemas.BifrostContextKeySpanID, spanID)
				}
				// Expose this exact tracer on the request context so transport-edge
				// handlers can open "transport" spans (client request parse, response
				// marshal) that nest under this root span. Using the same tracer instance
				// that created the root span keeps the spans in the same trace store.
				ctx.SetUserValue(schemas.BifrostContextKeyTracer, tracer)
			}
			// Capture request headers onto the trace when a connector has opted in.
			// Gated so there is no overhead when no observability plugin wants headers.
			if tracer.ShouldCaptureRequestHeaders() {
				headers := make(map[string]string)
				ctx.Request.Header.All()(func(key, value []byte) bool {
					headers[strings.ToLower(string(key))] = string(value)
					return true
				})
				tracer.SetTraceRequestHeaders(traceID, headers)
			}
			defer func() {
				deferred, _ := ctx.UserValue(schemas.BifrostContextKeyDeferTraceCompletion).(bool)
				// Completing here would flush an incomplete trace and recycle the span
				// the worker is still writing to.
				workerOwned := tracer.IsTraceCompletionDeferred(traceID)
				if !deferred && workerOwned {
					deferred = true
				}
				// Record response status on the root span
				if rootSpan != nil {
					tracer.SetAttribute(rootSpan, schemas.AttrHTTPResponseStatusCode, ctx.Response.StatusCode())
					tracer.SetAttribute(rootSpan, "http.status_code", ctx.Response.StatusCode())
					// The router resolves the route template only once it dispatches.
					if route, ok := ctx.UserValue(string(schemas.BifrostContextKeyHTTPRoute)).(string); ok && route != "" {
						tracer.SetAttribute(rootSpan, "http.route", route)
					}
					// For deferred (streaming) requests, the trace completer ends the root
					// span after the stream fully drains, so its latency reflects the whole
					// streamed response. Ending it here (at handler return) would close the
					// parent before the deferred llm.call span finishes, making the child
					// span appear longer than its parent in trace viewers.
					if !deferred {
						if ctx.Response.StatusCode() >= 400 {
							tracer.EndSpan(rootSpan, schemas.SpanStatusError, fmt.Sprintf("HTTP %d", ctx.Response.StatusCode()))
						} else {
							tracer.EndSpan(rootSpan, schemas.SpanStatusOk, "")
						}
					}
				}
				// Check if trace completion is deferred (for streaming requests)
				// If deferred, the streaming handler will complete the trace (and end the
				// root span via the trace completer) after the stream ends.
				if deferred {
					// Only this defer can see the transport logs, and the worker completes
					// the trace, so attach them and release it.
					if workerOwned {
						if transportLogs, ok := ctx.UserValue(schemas.BifrostContextKeyTransportPluginLogs).([]schemas.PluginLogEntry); ok && len(transportLogs) > 0 {
							tracer.AttachPluginLogs(traceID, transportLogs)
						}
						tracer.SignalTransportHandoff(traceID)
					}
					return
				}
				// Attach transport plugin logs to trace before completion
				if transportLogs, ok := ctx.UserValue(schemas.BifrostContextKeyTransportPluginLogs).([]schemas.PluginLogEntry); ok && len(transportLogs) > 0 {
					tracer.AttachPluginLogs(traceID, transportLogs)
				}
				// After response written - async flush
				tracer.CompleteAndFlushTrace(traceID)
			}()

			next(ctx)
		}
	}
}

// GetTracer returns the tracer instance for use by streaming handlers
func (m *TracingMiddleware) GetTracer() *tracing.Tracer {
	return m.tracer.Load()
}

// GetObservabilityPlugins filters and returns only observability plugins from a list of plugins.
// Uses Go type assertion to identify plugins implementing the ObservabilityPlugin interface.
func GetObservabilityPlugins(plugins []schemas.BasePlugin) []schemas.ObservabilityPlugin {
	if len(plugins) == 0 {
		return nil
	}

	obsPlugins := make([]schemas.ObservabilityPlugin, 0)
	for _, plugin := range plugins {
		if obsPlugin, ok := schemas.AsObservabilityPlugin(plugin); ok {
			obsPlugins = append(obsPlugins, obsPlugin)
		}
	}

	return obsPlugins
}

// AuthBypassedMiddleware marks every request as admitted without a credential check. The
// server installs it in place of AuthMiddleware.APIMiddleware when there is no config store
// (and so no auth at all), so handlers that require genuine auth for dangerous changes - which
// key off BifrostContextKeyAuthBypassed - still refuse them in that mode instead of reading an
// unmarked request as authenticated and failing open.
//
// The management API is as open here as with dashboard auth disabled, so the same browser rule
// applies: a request carrying an Origin reaches a non-whitelisted route only from a localhost
// origin, its own origin, or one listed by name in allowedOrigins (see
// refuseCrossOriginWhileAuthDisabled). Both lists are snapshots: without a config store the
// configuration only changes with a restart.
func AuthBypassedMiddleware(allowedOrigins, whitelistedRoutes []string) schemas.BifrostHTTPMiddleware {
	allowedOrigins = slices.Clone(allowedOrigins)
	whitelistedRoutes = slices.Clone(whitelistedRoutes)
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			// Only a request carrying an Origin can be refused, so CLI and SDK calls, which send
			// none, skip the route and origin checks entirely.
			if len(ctx.Request.Header.Peek("Origin")) > 0 &&
				!isAPIRouteWhitelistedAmong(string(ctx.Request.URI().PathOriginal()), whitelistedRoutes) &&
				refuseCrossOriginOnOpenAPI(ctx, allowedOrigins) {
				return
			}
			// Mirror the auth-disabled branch of the real middleware: the request
			// acts as the local admin for ordinary handlers, and the bypass marker
			// keeps the guards on dangerous changes closed.
			ctx.SetUserValue(schemas.IsLocalAdminContextKey, true)
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			next(ctx)
		}
	}
}

// appendMCPParamHeaders appends the Mcp-Param-* names a preflight asks for to allowed, which is
// returned unchanged when it asks for none.
func appendMCPParamHeaders(allowed string, requested []byte) string {
	isParam := func(name []byte) bool {
		return len(name) > len("mcp-param-") && bytes.EqualFold(name[:len("mcp-param-")], []byte("mcp-param-"))
	}
	// Sized first so the list is built in one allocation: appending to a string copies it per name.
	size := 0
	for name := range bytes.SplitSeq(requested, []byte(",")) {
		if name = bytes.TrimSpace(name); isParam(name) {
			size += len(", ") + len(name)
		}
	}
	if size == 0 {
		return allowed
	}
	var out strings.Builder
	out.Grow(len(allowed) + size)
	out.WriteString(allowed)
	for name := range bytes.SplitSeq(requested, []byte(",")) {
		if name = bytes.TrimSpace(name); isParam(name) {
			out.WriteString(", ")
			out.Write(name)
		}
	}
	return out.String()
}

// locationExternalKey is the request user value a handler sets when its Location
// header is a third party's URL that may share this host, such as an OAuth client's
// redirect_uri, so prefixLocation leaves it alone.
const locationExternalKey = "bf-location-external"

// markLocationExternal records that the response's Location leaves Bifrost: the
// base-path middleware will not pull it under server.base_path even when it is
// root-relative or on this host.
func markLocationExternal(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(locationExternalKey, true)
}
