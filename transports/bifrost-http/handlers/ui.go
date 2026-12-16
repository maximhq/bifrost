package handlers

import (
	"bytes"
	"errors"
	"io/fs"
	"mime"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// uiDevServerAddr is the Vite dev server address; a BIFROST_UI_PORT outside 1-65535 falls back to 3000, as in vite.config.mts.
func uiDevServerAddr() string {
	if port, err := strconv.ParseUint(strings.TrimSpace(os.Getenv("BIFROST_UI_PORT")), 10, 16); err == nil && port != 0 {
		return "localhost:" + strconv.FormatUint(port, 10)
	}
	return "localhost:3000"
}

// ShellRewriter may rewrite the pre-hydration HTML shell before it is served.
//
// It is the seam the enterprise build uses to point the shell's logo at a
// custom asset, so a branded deployment does not flash the Bifrost mark
// for the moment before the bundle boots. OSS leaves it nil and serves the
// embedded document exactly as bundled.
//
// It runs on the request path for every HTML document, so an implementation
// must be cheap and must return data unchanged when it has nothing to do.
type ShellRewriter func(ctx *fasthttp.RequestCtx, data []byte) []byte

// UIHandler handles UI routes.
type UIHandler struct {
	uiContent fs.FS
	// uiDevClient proxies dashboard requests to the local Vite dev server.
	// It is only set when dev mode is enabled (see NewUIHandler); nil otherwise.
	uiDevClient *fasthttp.HostClient
	// uiDevAddr is the host:port uiDevClient dials.
	uiDevAddr string
	// devTunnelIdleTimeout closes a tunnelled dev WebSocket that carries nothing either way for this long.
	devTunnelIdleTimeout time.Duration
	// shellRewriter rewrites the pre-hydration shell. nil disables the rewrite
	// entirely, which is the OSS path.
	shellRewriter ShellRewriter
	// basePathShells maps embedded HTML paths to their base-path-adjusted copy; nil without a base path.
	basePathShells map[string][]byte
}

// NewUIHandler creates a new UIHandler instance. shellRewriter may be nil, in
// which case index.html is always served exactly as embedded. basePath is the
// normalized server.base_path ("" at the domain root); when set, every
// embedded HTML document is rewritten for it once, here, and served from
// memory afterwards. uiContent is required.
func NewUIHandler(uiContent fs.FS, shellRewriter ShellRewriter, basePath string) (*UIHandler, error) {
	if uiContent == nil {
		return nil, MissingDependency("ui", "uiContent")
	}
	h := &UIHandler{
		uiContent:      uiContent,
		shellRewriter:  shellRewriter,
		basePathShells: buildBasePathShells(uiContent, basePath),
	}
	// Only wire the dev-server proxy client when running in dev mode. Timeouts
	// guard against the local Vite server hanging dashboard requests if it is
	// unresponsive, falling back to the embedded UI instead.
	if IsDevMode() {
		h.uiDevAddr = uiDevServerAddr()
		h.devTunnelIdleTimeout = devTunnelIdleTimeout
		h.uiDevClient = &fasthttp.HostClient{
			Addr:         h.uiDevAddr,
			ReadTimeout:  5 * time.Second,
			WriteTimeout: 5 * time.Second,
		}
	}
	return h, nil
}

// RegisterRoutes registers the UI routes with the provided router.
func (h *UIHandler) RegisterRoutes(router *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	router.GET("/", lib.ChainMiddlewares(h.serveDashboard, middlewares...))
	router.GET("/{filepath:*}", lib.ChainMiddlewares(h.serveDashboard, middlewares...))
}

// serveDashboard serves the dashboard UI.
func (h *UIHandler) serveDashboard(ctx *fasthttp.RequestCtx) {
	// Get the request path
	requestPath := string(ctx.Path())

	// An /api path that reached this catch-all has no handler (for example the
	// logging plugin is not loaded). Answer with a JSON 404 rather than the SPA
	// shell, which clients would parse as HTML.
	if requestPath == "/api" || strings.HasPrefix(requestPath, "/api/") {
		SendError(ctx, fasthttp.StatusNotFound, "Route not found: "+requestPath)
		return
	}

	if IsDevMode() && h.serveDevDashboard(ctx) {
		return
	}

	// Clean the path to prevent directory traversal
	cleanPath := path.Clean(requestPath)

	// Handle .txt files - map from /{page}.txt to /{page}/index.txt
	if strings.HasSuffix(cleanPath, ".txt") {
		// Remove .txt extension and add /index.txt
		basePath := strings.TrimSuffix(cleanPath, ".txt")
		if basePath == "/" || basePath == "" {
			basePath = "/index"
		}
		cleanPath = basePath + "/index.txt"
	}

	// Remove leading slash and add ui prefix
	if cleanPath == "/" {
		cleanPath = "ui/index.html"
	} else {
		cleanPath = "ui" + cleanPath
	}

	// Block hidden directories and files (any path segment starting with .)
	segments := strings.Split(cleanPath, "/")
	for _, segment := range segments {
		if strings.HasPrefix(segment, ".") {
			ctx.SetStatusCode(fasthttp.StatusNotFound)
			ctx.SetBodyString("404 - Not found")
			return
		}
	}

	// Block sensitive files
	baseName := filepath.Base(cleanPath)
	sensitiveFiles := []string{"package.json", "package-lock.json"}
	for _, sensitive := range sensitiveFiles {
		if baseName == sensitive {
			ctx.SetStatusCode(fasthttp.StatusNotFound)
			ctx.SetBodyString("404 - Not found")
			return
		}
	}

	// Check if this is a static asset request (has file extension)
	hasExtension := strings.Contains(filepath.Base(cleanPath), ".")

	// Try to read the file from embedded filesystem
	data, err := fs.ReadFile(h.uiContent, cleanPath)
	if err != nil {

		// If it's a static asset (has extension) and not found, return 404
		if hasExtension {
			ctx.SetStatusCode(fasthttp.StatusNotFound)
			ctx.SetBodyString("404 - Static asset not found: " + requestPath)
			return
		}

		// For routes without extensions (SPA routing), try {path}/index.html first
		if !hasExtension {
			indexPath := cleanPath + "/index.html"
			data, err = fs.ReadFile(h.uiContent, indexPath)
			if err == nil {
				cleanPath = indexPath
			} else {
				// If that fails, serve root index.html as fallback
				data, err = fs.ReadFile(h.uiContent, "ui/index.html")
				if err != nil {
					ctx.SetStatusCode(fasthttp.StatusNotFound)
					ctx.SetBodyString("404 - File not found")
					return
				}
				cleanPath = "ui/index.html"
			}
		} else {
			ctx.SetStatusCode(fasthttp.StatusNotFound)
			ctx.SetBodyString("404 - File not found")
			return
		}
	}

	if h.basePathShells != nil {
		if shell, ok := h.basePathShells[cleanPath]; ok {
			data = shell
			if h.shellRewriter != nil {
				// The rewriter may edit its input in place; keep the cached shell intact.
				data = bytes.Clone(shell)
			}
		}
	}

	// Give the build a chance to rewrite the static skeleton before it goes out
	// — see ShellRewriter. nil on OSS, where the embedded bytes are served
	// untouched.
	if h.shellRewriter != nil && filepath.Ext(cleanPath) == ".html" {
		data = h.shellRewriter(ctx, data)
	}

	// Set content type based on file extension
	ext := filepath.Ext(cleanPath)
	contentType := mime.TypeByExtension(ext)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	ctx.SetContentType(contentType)

	// Set cache headers for static assets
	if strings.HasPrefix(cleanPath, "ui/assets/") {
		ctx.Response.Header.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else if ext == ".html" {
		ctx.Response.Header.Set("Cache-Control", "no-cache")
	} else {
		ctx.Response.Header.Set("Cache-Control", "public, max-age=3600")
	}

	// Send the file content
	ctx.SetBody(data)
}

// rootAbsoluteRef matches a src/href attribute pointing at a root-absolute path,
// double-quoted, single-quoted or unquoted (the shell's inline "upgrading"
// markup is unquoted), but not a protocol-relative "//host" URL.
var rootAbsoluteRef = regexp.MustCompile(`\b(src|href)=(["']?)/([^/])`)

// openingHeadTag matches <head> with or without attributes, but not <header>.
var openingHeadTag = regexp.MustCompile(`(?i)<head(\s[^>]*)?>`)

// buildBasePathShells returns a copy of every embedded HTML document adjusted
// for basePath, or nil when basePath is empty. Root-absolute src/href
// references get the prefix, and window.__BIFROST_BASE_PATH__ is set at the
// top of <head> so the bundle can resolve chunks, API calls and routes
// against it (see ui/lib/utils/basePath.ts and renderBuiltUrl in
// ui/vite.config.mts). basePath is spliced into HTML attributes and a JS
// string literal unescaped, so only a value lib.NormalizeBasePath returns
// unchanged is used: that limits it to URL-unreserved characters and "/". Any
// other value is refused and the shell is served as embedded.
func buildBasePathShells(uiContent fs.FS, basePath string) map[string][]byte {
	if basePath == "" {
		return nil
	}
	if normalized, err := lib.NormalizeBasePath(basePath); err != nil || normalized != basePath {
		logger.Error("ui: refusing to rewrite the UI shell for non-canonical base path %q", basePath)
		return nil
	}
	shells := make(map[string][]byte)
	_ = fs.WalkDir(uiContent, "ui", func(filePath string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(filePath) != ".html" {
			return nil
		}
		data, readErr := fs.ReadFile(uiContent, filePath)
		if readErr != nil {
			return nil
		}
		shells[filePath] = applyBasePathToShell(data, basePath)
		return nil
	})
	return shells
}

// applyBasePathToShell prefixes root-absolute src/href references in one HTML
// document with basePath and injects the window.__BIFROST_BASE_PATH__ script
// right after the opening <head> tag (or at the start, when there is none).
func applyBasePathToShell(data []byte, basePath string) []byte {
	out := rootAbsoluteRef.ReplaceAll(data, []byte("${1}=${2}"+basePath+"/${3}"))
	script := []byte(`<script>window.__BIFROST_BASE_PATH__="` + basePath + `"</script>`)
	if loc := openingHeadTag.FindIndex(out); loc != nil {
		at := loc[1]
		return append(out[:at:at], append(script, out[at:]...)...)
	}
	return append(script, out...)
}

// serveDevDashboard proxies dashboard requests to the local Vite dev server.
// Restricted to loopback clients: if the dev server happens to be bound to a
// non-loopback address, a remote client must not be able to tunnel to
// Vite-internal endpoints (e.g. /@fs/) via this proxy.
func (h *UIHandler) serveDevDashboard(ctx *fasthttp.RequestCtx) bool {
	if h.uiDevClient == nil {
		return false
	}
	if !ctx.RemoteIP().IsLoopback() {
		return false
	}
	if isWebSocketUpgrade(ctx) {
		if !isViteWebSocket(ctx) {
			ctx.Error("only the dev server's hot-reload WebSocket is proxied", fasthttp.StatusBadRequest)
			return true
		}
		h.tunnelDevWebSocket(ctx)
		return true
	}

	var req fasthttp.Request
	var resp fasthttp.Response
	ctx.Request.CopyTo(&req)
	req.URI().SetScheme("http")
	req.URI().SetHost(h.uiDevAddr)
	req.Header.SetHost(h.uiDevAddr)

	if err := h.uiDevClient.Do(&req, &resp); err != nil {
		// Dev server unreachable (e.g. Vite not running); fall back to the
		// embedded UI by signalling the caller to serve from uiContent.
		return false
	}

	resp.CopyTo(&ctx.Response)
	return true
}

// devTunnelIdleTimeout is how long a tunnelled dev WebSocket may carry nothing
// in either direction before it is closed. The Vite client sends a ping every
// 30 seconds that the server does not answer, so the limit covers the whole
// tunnel rather than each direction.
const devTunnelIdleTimeout = 2 * time.Minute

// viteWebSocketProtocols are the subprotocols the Vite client opens: the
// hot-reload socket, and the ping it sends to see whether the server is back.
var viteWebSocketProtocols = []string{"vite-hmr", "vite-ping"}

// isWebSocketUpgrade reports whether the request asks to switch its connection
// to the WebSocket protocol.
func isWebSocketUpgrade(ctx *fasthttp.RequestCtx) bool {
	return ctx.Request.Header.ConnectionUpgrade() &&
		strings.EqualFold(string(ctx.Request.Header.Peek(fasthttp.HeaderUpgrade)), "websocket")
}

// isViteWebSocket reports whether the upgrade offers one of the Vite client's
// subprotocols, the only WebSockets the dev proxy tunnels.
func isViteWebSocket(ctx *fasthttp.RequestCtx) bool {
	for _, offered := range strings.Split(string(ctx.Request.Header.Peek("Sec-WebSocket-Protocol")), ",") {
		for _, protocol := range viteWebSocketProtocols {
			if strings.TrimSpace(offered) == protocol {
				return true
			}
		}
	}
	return false
}

// tunnelDevWebSocket hands a Vite WebSocket upgrade to the dev server on a
// connection of its own and copies bytes both ways until either side closes or
// nothing crosses the tunnel for devTunnelIdleTimeout.
// It never goes through uiDevClient: that client reads the 101 as a finished
// response and returns the upgraded connection to its pool, so the next page
// request would be written into the socket and the caller's frames would be
// read as HTTP requests.
func (h *UIHandler) tunnelDevWebSocket(ctx *fasthttp.RequestCtx) {
	upstream, err := net.DialTimeout("tcp", h.uiDevAddr, 5*time.Second)
	if err != nil {
		ctx.Error("dashboard dev server unreachable", fasthttp.StatusBadGateway)
		return
	}
	var req fasthttp.Request
	ctx.Request.CopyTo(&req)
	// WriteTo takes the Host from the parsed URI, so both have to name the dev server.
	req.URI().SetHost(h.uiDevAddr)
	req.Header.SetHost(h.uiDevAddr)
	if err = upstream.SetWriteDeadline(time.Now().Add(5 * time.Second)); err == nil {
		_, err = req.WriteTo(upstream)
	}
	if err == nil {
		err = upstream.SetWriteDeadline(time.Time{})
	}
	if err != nil {
		upstream.Close()
		ctx.Error("dashboard dev server unreachable", fasthttp.StatusBadGateway)
		return
	}

	// The dev server writes the 101 itself, through the tunnel.
	ctx.HijackSetNoResponse(true)
	ctx.Hijack(func(client net.Conn) {
		_ = client.SetDeadline(time.Time{})
		t := newDevTunnel(h.devTunnelIdleTimeout)
		done := make(chan struct{})
		go func() {
			t.copy(upstream, client)
			t.stop(client, upstream)
			close(done)
		}()
		t.copy(client, upstream)
		t.stop(client, upstream)
		<-done
		upstream.Close()
	})
}

// devTunnel copies a hijacked dev WebSocket both ways and closes it once
// nothing has crossed it in either direction for idle.
type devTunnel struct {
	idle     time.Duration
	last     atomic.Int64 // unix nanoseconds of the last byte read in either direction
	stopping atomic.Bool
}

// newDevTunnel returns a tunnel whose inactivity clock starts now. An idle of
// zero or less never times out.
func newDevTunnel(idle time.Duration) *devTunnel {
	t := &devTunnel{idle: idle}
	t.last.Store(time.Now().UnixNano())
	return t
}

// copy copies src to dst until either fails, the tunnel is stopping, or
// nothing crossed the tunnel for idle. A read deadline that passes while the
// other direction was active is extended rather than ending the copy.
func (t *devTunnel) copy(dst, src net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		if t.idle > 0 {
			deadline := time.Unix(0, t.last.Load()).Add(t.idle)
			if err := src.SetReadDeadline(deadline); err != nil {
				return
			}
		}
		// stop sets its past deadline after raising stopping, so checking here
		// catches a stop whose deadline this iteration just overwrote.
		if t.stopping.Load() {
			return
		}
		n, err := src.Read(buf)
		if n > 0 {
			now := time.Now()
			t.last.Store(now.UnixNano())
			if t.idle > 0 {
				if werr := dst.SetWriteDeadline(now.Add(t.idle)); werr != nil || t.stopping.Load() {
					return
				}
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err == nil {
			continue
		}
		var netErr net.Error
		if t.stopping.Load() || !errors.As(err, &netErr) || !netErr.Timeout() || t.idle <= 0 {
			return
		}
		if time.Since(time.Unix(0, t.last.Load())) >= t.idle {
			return
		}
	}
}

// stop ends both copies: a past deadline unblocks reads and writes on the
// hijacked client connection, whose Close does nothing while the server owns it.
func (t *devTunnel) stop(client, upstream net.Conn) {
	t.stopping.Store(true)
	past := time.Unix(1, 0)
	_ = client.SetDeadline(past)
	_ = upstream.SetDeadline(past)
}
