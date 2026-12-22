package handlers

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const uiTestShell = `<!doctype html>
<html lang="en">
	<head>
		<link rel="icon" type="image/x-icon" href="/favicon.ico" />
		<script>var up = "<img class=l src=/bifrost-logo.webp>";</script>
		<script type="module" crossorigin src="/assets/index-abc.js"></script>
		<link rel="modulepreload" crossorigin href="/assets/chunk-def.js">
	</head>
	<body><a href="https://getbifrost.ai">Bifrost</a><a href="//cdn.example">cdn</a><img src="/bifrost-logo.webp" /></body>
</html>`

// uiTestFS returns an in-memory UI bundle: the uiTestShell page, a JS asset and
// a favicon.
func uiTestFS() fstest.MapFS {
	return fstest.MapFS{
		"ui/index.html":           {Data: []byte(uiTestShell)},
		"ui/assets/index-abc.js":  {Data: []byte("console.log(1)")},
		"ui/assets/app-xyz.js":    {Data: []byte("console.log('plain')")},
		"ui/assets/app-xyz.js.br": {Data: []byte("brotli-body")},
		"ui/assets/app-xyz.js.gz": {Data: []byte("gzip-body")},
		"ui/index.html.br":        {Data: []byte("stale-brotli-shell")},
		"ui/favicon.ico":          {Data: []byte("ico")},
	}
}

// newUIHandler builds the UI handler over the test files, failing tb on an error.
func newUIHandler(tb testing.TB, shellRewriter ShellRewriter, basePath string) *UIHandler {
	tb.Helper()
	h, err := NewUIHandler(uiTestFS(), shellRewriter, basePath)
	if err != nil {
		tb.Fatal(err)
	}
	return h
}

// serveUITest sends a GET for path through the handler's dashboard route and
// returns the request context holding the response.
func serveUITest(h *UIHandler, path string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI(path)
	h.serveDashboard(ctx)
	return ctx
}

// TestUIHandler_NoBasePathServesShellUnchanged pins the default: the shell is
// served byte-for-byte as embedded and no rewritten copies are kept.
func TestUIHandler_NoBasePathServesShellUnchanged(t *testing.T) {
	h := newUIHandler(t, nil, "")
	assert.Nil(t, h.basePathShells)
	for _, path := range []string{"/", "/workspace/logs"} {
		ctx := serveUITest(h, path)
		assert.Equal(t, uiTestShell, string(ctx.Response.Body()), path)
	}
}

// TestUIHandler_BasePathRewritesShell checks root-absolute src/href refs gain the
// prefix (quoted and unquoted), external and protocol-relative URLs do not, and
// the runtime global is set at the top of <head>, for the root and SPA routes.
func TestUIHandler_BasePathRewritesShell(t *testing.T) {
	h := newUIHandler(t, nil, "/tools/llm-gw")
	for _, path := range []string{"/", "/workspace/logs", "/login"} {
		body := string(serveUITest(h, path).Response.Body())
		assert.Contains(t, body, `<head><script>window.__BIFROST_BASE_PATH__="/tools/llm-gw"</script>`, path)
		assert.Contains(t, body, `href="/tools/llm-gw/favicon.ico"`, path)
		assert.Contains(t, body, `src=/tools/llm-gw/bifrost-logo.webp>`, path)
		assert.Contains(t, body, `src="/tools/llm-gw/assets/index-abc.js"`, path)
		assert.Contains(t, body, `href="/tools/llm-gw/assets/chunk-def.js"`, path)
		assert.Contains(t, body, `<img src="/tools/llm-gw/bifrost-logo.webp" />`, path)
		assert.Contains(t, body, `href="https://getbifrost.ai"`, path)
		assert.Contains(t, body, `href="//cdn.example"`, path)
		assert.NotContains(t, body, `"/assets/`, path)
	}
	// Static assets are served untouched; the prefix is stripped before routing.
	assert.Equal(t, "console.log(1)", string(serveUITest(h, "/assets/index-abc.js").Response.Body()))
}

// TestUIHandler_NonCanonicalBasePathNotSpliced pins that the shell rewrite
// only splices a value lib.NormalizeBasePath returns unchanged. Anything else
// (markup, a trailing slash, a missing leading slash) is refused and the shell
// is served as embedded, so a caller that skips normalization cannot inject
// into the HTML or the inline script.
func TestUIHandler_NonCanonicalBasePathNotSpliced(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, basePath := range []string{`/x"><script>alert(1)</script>`, `/x";alert(1);//`, "/bifrost/", "bifrost", "/a/../b"} {
		h := newUIHandler(t, nil, basePath)
		assert.Nil(t, h.basePathShells, basePath)
		assert.Equal(t, uiTestShell, string(serveUITest(h, "/").Response.Body()), basePath)
	}
}

// TestUIHandler_BasePathShellRewriterSeesPrefixedShell checks the build's
// ShellRewriter still runs, on the base-path-adjusted document.
func TestUIHandler_BasePathShellRewriterSeesPrefixedShell(t *testing.T) {
	var seen string
	rewriter := func(_ *fasthttp.RequestCtx, data []byte) []byte {
		seen = string(data)
		return []byte(strings.ToUpper(string(data)))
	}
	h := newUIHandler(t, rewriter, "/bifrost")
	body := string(serveUITest(h, "/").Response.Body())
	assert.Contains(t, seen, `window.__BIFROST_BASE_PATH__="/bifrost"`)
	assert.Contains(t, body, `WINDOW.__BIFROST_BASE_PATH__="/BIFROST"`)
}

// TestUIHandler_BasePathShellRewriterCannotMutateCache checks a ShellRewriter
// that edits its input in place does not change the cached base-path shell
// that later requests are served from.
func TestUIHandler_BasePathShellRewriterCannotMutateCache(t *testing.T) {
	var seen []string
	rewriter := func(_ *fasthttp.RequestCtx, data []byte) []byte {
		seen = append(seen, string(data))
		copy(data, "MUTATED")
		return data
	}
	h := newUIHandler(t, rewriter, "/bifrost")
	serveUITest(h, "/")
	serveUITest(h, "/workspace/logs")
	if assert.Len(t, seen, 2) {
		assert.True(t, strings.HasPrefix(seen[1], "<!doctype html>"), "second request saw a mutated shell: %.20q", seen[1])
	}
}

// TestApplyBasePathToShell_HeadWithAttributes checks the runtime global goes
// right after an opening <head> that carries attributes, not before the
// doctype, and that a <header> element is not mistaken for <head>.
func TestApplyBasePathToShell_HeadWithAttributes(t *testing.T) {
	script := `<script>window.__BIFROST_BASE_PATH__="/b"</script>`
	for _, head := range []string{`<head lang="en">`, "<head\n\tdata-theme=\"dark\">", `<head>`} {
		doc := "<!doctype html><html>" + head + "<title>x</title></head><body><header>h</header></body></html>"
		out := string(applyBasePathToShell([]byte(doc), "/b"))
		assert.True(t, strings.HasPrefix(out, "<!doctype html>"), head)
		assert.Contains(t, out, head+script, head)
	}
	out := string(applyBasePathToShell([]byte(`<html><body><header>h</header></body></html>`), "/b"))
	assert.True(t, strings.HasPrefix(out, script), "no <head>: falls back to document start")
	assert.Contains(t, out, "<header>h</header>")
}

// TestApplyBasePathToShell_QuoteStyles pins that root-absolute refs get the
// prefix whether the attribute is double-quoted, single-quoted or unquoted,
// keeping the original quote, while protocol-relative refs are left alone.
func TestApplyBasePathToShell_QuoteStyles(t *testing.T) {
	doc := `<head></head><script src="/assets/a.js"></script><script src='/assets/b.js'></script><img src=/c.webp><a href='//cdn.example/x'>`
	out := string(applyBasePathToShell([]byte(doc), "/b"))
	assert.Contains(t, out, `src="/b/assets/a.js"`)
	assert.Contains(t, out, `src='/b/assets/b.js'`)
	assert.Contains(t, out, `src=/b/c.webp>`)
	assert.Contains(t, out, `href='//cdn.example/x'`)
}

// BenchmarkUIHandler_ServeShell measures the per-request cost of serving the
// HTML shell: at the domain root, under a base path (one map load), and under a
// base path with a ShellRewriter (which also clones the cached shell), plus a
// static asset for comparison.
func BenchmarkUIHandler_ServeShell(b *testing.B) {
	identity := func(_ *fasthttp.RequestCtx, data []byte) []byte { return data }
	cases := []struct {
		name string
		h    *UIHandler
		path string
	}{
		{"root", newUIHandler(b, nil, ""), "/workspace/logs"},
		{"prefixed", newUIHandler(b, nil, "/bifrost"), "/workspace/logs"},
		{"prefixed_rewriter", newUIHandler(b, identity, "/bifrost"), "/workspace/logs"},
		{"asset", newUIHandler(b, nil, "/bifrost"), "/assets/index-abc.js"},
		{"asset_precompressed", newUIHandler(b, nil, "/bifrost"), "/assets/app-xyz.js"},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(c.path)
			ctx.Request.Header.Set(fasthttp.HeaderAcceptEncoding, "gzip, deflate, br, zstd")
			b.ReportAllocs()
			for b.Loop() {
				ctx.Response.Reset()
				c.h.serveDashboard(ctx)
			}
		})
	}
}

// serveUITestWithEncoding sends a GET for path with the given Accept-Encoding header.
func serveUITestWithEncoding(h *UIHandler, path, acceptEncoding string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI(path)
	if acceptEncoding != "" {
		ctx.Request.Header.Set(fasthttp.HeaderAcceptEncoding, acceptEncoding)
	}
	h.serveDashboard(ctx)
	return ctx
}

// TestServeDashboardSendsPrecompressedAssets pins which stored copy an asset request gets for
// each Accept-Encoding, and that every variant keeps the asset's type and cache policy.
func TestServeDashboardSendsPrecompressedAssets(t *testing.T) {
	h := newUIHandler(t, nil, "")
	cases := []struct {
		name           string
		acceptEncoding string
		wantBody       string
		wantEncoding   string
	}{
		{"brotli preferred", "gzip, deflate, br, zstd", "brotli-body", "br"},
		{"gzip only", "gzip", "gzip-body", "gzip"},
		{"brotli refused with q=0", "br;q=0, gzip;q=0.8", "gzip-body", "gzip"},
		{"gzip weighted above brotli", "br;q=0.1, gzip;q=1", "gzip-body", "gzip"},
		{"gzip weighted above brotli by wildcard", "gzip;q=0.9, *;q=0.2", "gzip-body", "gzip"},
		{"equal weights prefer brotli", "gzip;q=0.5, br;q=0.5", "brotli-body", "br"},
		{"brotli weighted above gzip", "gzip;q=0.3, br;q=0.8", "brotli-body", "br"},
		{"names are case-insensitive", "GZIP", "gzip-body", "gzip"},
		{"wildcard", "*", "brotli-body", "br"},
		{"wildcard with brotli refused", "br;q=0, *", "gzip-body", "gzip"},
		{"everything refused", "br;q=0, gzip;q=0.0", "console.log('plain')", ""},
		{"unsupported encoding", "deflate, zstd", "console.log('plain')", ""},
		{"no header", "", "console.log('plain')", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := serveUITestWithEncoding(h, "/assets/app-xyz.js", c.acceptEncoding)
			assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
			assert.Equal(t, c.wantBody, string(ctx.Response.Body()))
			assert.Equal(t, c.wantEncoding, string(ctx.Response.Header.Peek(fasthttp.HeaderContentEncoding)))
			assert.Equal(t, fasthttp.HeaderAcceptEncoding, string(ctx.Response.Header.Peek(fasthttp.HeaderVary)))
			assert.Contains(t, string(ctx.Response.Header.ContentType()), "javascript")
			assert.Equal(t, "public, max-age=31536000, immutable", string(ctx.Response.Header.Peek("Cache-Control")))
		})
	}
}

// TestServeDashboardPrecompressedFallbacks pins the paths that stay on the plain body: an asset
// the build stored no copy of, the HTML shell (rewritten per request), and a missing asset.
func TestServeDashboardPrecompressedFallbacks(t *testing.T) {
	h := newUIHandler(t, nil, "/bifrost")

	ctx := serveUITestWithEncoding(h, "/assets/index-abc.js", "br, gzip")
	assert.Equal(t, "console.log(1)", string(ctx.Response.Body()))
	assert.Empty(t, ctx.Response.Header.Peek(fasthttp.HeaderContentEncoding))

	for _, path := range []string{"/", "/index.html", "/workspace/logs"} {
		ctx = serveUITestWithEncoding(h, path, "br, gzip")
		assert.Empty(t, ctx.Response.Header.Peek(fasthttp.HeaderContentEncoding), path)
		assert.Empty(t, ctx.Response.Header.Peek(fasthttp.HeaderVary), path)
		assert.Contains(t, string(ctx.Response.Body()), `window.__BIFROST_BASE_PATH__`, path)
	}

	ctx = serveUITestWithEncoding(h, "/assets/gone-123.js", "br, gzip")
	assert.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode())
	assert.True(t, strings.HasPrefix(string(ctx.Response.Body()), "404 - Static asset not found"))
}

// TestServeDashboardKeepsEarlierVaryValues pins that an asset response adds Accept-Encoding to the
// Vary values set before it (CORS sets Vary: Origin), so a shared cache keys on both.
func TestServeDashboardKeepsEarlierVaryValues(t *testing.T) {
	h := newUIHandler(t, nil, "")
	for _, path := range []string{"/assets/app-xyz.js", "/assets/index-abc.js"} {
		for _, existing := range []string{"Origin", "origin, accept-encoding"} {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(path)
			ctx.Request.Header.Set(fasthttp.HeaderAcceptEncoding, "br")
			ctx.Response.Header.Set(fasthttp.HeaderVary, existing)
			h.serveDashboard(ctx)

			var values []string
			for _, v := range ctx.Response.Header.PeekAll(fasthttp.HeaderVary) {
				for _, part := range strings.Split(string(v), ",") {
					values = append(values, strings.ToLower(strings.TrimSpace(part)))
				}
			}
			assert.ElementsMatch(t, []string{"origin", "accept-encoding"}, values, "%s with Vary %q", path, existing)
		}
	}
}

func TestAcceptsEncoding(t *testing.T) {
	cases := []struct {
		header string
		token  string
		want   bool
	}{
		{"br", "br", true},
		{"gzip, br", "br", true},
		{" gzip ; q=0.5 ", "gzip", true},
		{"gzip;q=0", "gzip", false},
		{"gzip; Q=0.000", "gzip", false},
		{"brotli", "br", false},
		{"*;q=0", "br", false},
		{"*;q=0.1", "br", true},
		{"br;q=0, *", "br", false},
		{"", "br", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, acceptsEncoding([]byte(c.header), c.token), "%q accepts %q", c.header, c.token)
	}
}

func TestEncodingQuality(t *testing.T) {
	cases := []struct {
		header string
		want   int
	}{
		{"br", 1000},
		{"br;q=0.5", 500},
		{"br; q=0.05", 50},
		{"br;q=1.000", 1000},
		{"br;q=0", 0},
		{"br;q=1.5", 0},
		{"br;q=0.1234", 0},
		{"br;q=abc", 0},
		{"gzip;q=0.9, *;q=0.25", 250},
		{"gzip", 0},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, encodingQuality([]byte(c.header), "br"), "%q", c.header)
	}
}

func TestServeDashboardAPIPathsReturnJSONNotFound(t *testing.T) {
	h := newUIHandler(t, nil, "")

	for _, path := range []string{"/api", "/api/logs", "/api/logs/stats", "/api/mcp-logs/anything"} {
		ctx := serveUITest(h, path)

		assert.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode(), path)
		assert.True(t, strings.HasPrefix(string(ctx.Response.Header.ContentType()), "application/json"), path)
		assert.Contains(t, string(ctx.Response.Body()), "Route not found: "+path, path)
	}
}

func TestServeDashboardKeepsNonAPIPathsOnTheSPAPath(t *testing.T) {
	h := newUIHandler(t, nil, "")

	for _, path := range []string{"/apiary", "/dashboard/api-keys"} {
		body := string(serveUITest(h, path).Response.Body())
		assert.NotContains(t, body, "Route not found", path)
	}
}

// TestServeDashboardMissingAssetBody pins the body the dashboard's chunk-failure probe
// (ui/lib/utils/versionSkew.ts MISSING_ASSET_BODY_PREFIX, and the inline script in
// ui/index.html) matches to tell a rollout apart from a proxy or extension blocking
// the file. Changing this text makes every upgrade show the "couldn't load" message.
func TestServeDashboardMissingAssetBody(t *testing.T) {
	h := newUIHandler(t, nil, "")

	for _, path := range []string{"/assets/trending-up-CnicU8gss.js", "/assets/logs-A1.css"} {
		ctx := serveUITest(h, path)
		assert.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode(), path)
		assert.True(t, strings.HasPrefix(string(ctx.Response.Body()), "404 - Static asset not found"), path)
	}

	// A chunk the build does have is served, so the probe classifies its failure as blocked.
	ctx := serveUITest(h, "/assets/index-abc.js")
	assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
}

func TestUIDevServerAddr(t *testing.T) {
	cases := map[string]string{
		"":       "localhost:3000",
		" 3101 ": "localhost:3101",
		"65535":  "localhost:65535",
		"0":      "localhost:3000",
		"65536":  "localhost:3000",
		"70000":  "localhost:3000",
		"-1":     "localhost:3000",
		"+3101":  "localhost:3000",
		"abc":    "localhost:3000",
		"3101.5": "localhost:3000",
	}
	for raw, want := range cases {
		t.Setenv("BIFROST_UI_PORT", raw)
		assert.Equal(t, want, uiDevServerAddr(), "BIFROST_UI_PORT=%q", raw)
	}
}

func TestNewUIHandler_DevModeUsesConfiguredUIPort(t *testing.T) {
	t.Setenv("BIFROST_UI_DEV", "true")
	t.Setenv("BIFROST_UI_PORT", "3101")
	if !IsDevMode() {
		t.Skip("dev mode needs the dev build tag")
	}
	h := newUIHandler(t, nil, "")
	assert.Equal(t, "localhost:3101", h.uiDevAddr)
	assert.Equal(t, "localhost:3101", h.uiDevClient.Addr)
}

// startFakeUIDevServer stands in for the Vite dev server on a loopback port: a
// WebSocket upgrade is answered with 101 and every byte after it is echoed back
// (with ?mode=silent it is read and never answered, with ?mode=close the
// connection is closed right after the 101), and any other request gets a 200
// "page" on a keep-alive connection. It
// returns the address, a counter of the upgrades it received and the Host
// header of each upgrade.
func startFakeUIDevServer(t *testing.T) (string, *atomic.Int32, chan string) {
	t.Helper()
	upgrades := &atomic.Int32{}
	upgradeHosts := make(chan string, 16)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
						upgrades.Add(1)
						upgradeHosts <- req.Host
						io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
						switch req.URL.Query().Get("mode") {
						case "silent":
							io.Copy(io.Discard, br)
						case "close":
						default:
							io.Copy(conn, br)
						}
						return
					}
					io.Copy(io.Discard, req.Body)
					io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: 4\r\n\r\npage")
				}
			}()
		}
	}()
	return ln.Addr().String(), upgrades, upgradeHosts
}

// startDevDashboardProxy serves the UI handler's dev proxy on a loopback port,
// in front of a fake dev server, and returns its address and the fake server's
// upgrade counter. idle is the tunnel idle timeout.
func startDevDashboardProxy(t *testing.T, idle time.Duration) (string, *atomic.Int32) {
	addr, upgrades, _, _ := startDevDashboardProxyWithHosts(t, idle)
	return addr, upgrades
}

// startDevDashboardProxyWithHosts is startDevDashboardProxy that also returns
// the fake dev server's address and the Host header of each upgrade it got.
func startDevDashboardProxyWithHosts(t *testing.T, idle time.Duration) (string, *atomic.Int32, string, chan string) {
	t.Helper()
	h := newUIHandler(t, nil, "")
	devAddr, upgrades, upgradeHosts := startFakeUIDevServer(t)
	h.uiDevAddr = devAddr
	h.uiDevClient = &fasthttp.HostClient{Addr: devAddr, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	h.devTunnelIdleTimeout = idle

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		if !h.serveDevDashboard(ctx) {
			ctx.SetStatusCode(fasthttp.StatusBadGateway)
		}
	}}
	go server.Serve(ln)
	t.Cleanup(func() { server.Shutdown() })
	return ln.Addr().String(), upgrades, devAddr, upgradeHosts
}

// sendWebSocketUpgrade opens a connection to addr, sends a WebSocket upgrade
// for target offering protocol (none when empty) and returns the connection, a
// reader on it and the response head.
func sendWebSocketUpgrade(t *testing.T, addr, target, protocol string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	head := "GET " + target + " HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"
	if protocol != "" {
		head += "Sec-WebSocket-Protocol: " + protocol + "\r\n"
	}
	_, err = io.WriteString(conn, head+"\r\n")
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	return conn, br, resp
}

// TestServeDevDashboardTunnelsWebSocketUpgrades pins the dev proxy for the
// Vite client's sockets: an upgrade from a loopback caller is tunnelled to the
// dev server, bytes flow both ways after the 101, and the page requests that
// follow still reach the dev server rather than the upgraded connection.
func TestServeDevDashboardTunnelsWebSocketUpgrades(t *testing.T) {
	for _, protocol := range []string{"vite-hmr", "vite-ping", "other, vite-hmr"} {
		t.Run(protocol, func(t *testing.T) {
			addr, upgrades := startDevDashboardProxy(t, time.Minute)
			conn, br, resp := sendWebSocketUpgrade(t, addr, "/?token=abc", protocol)
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

			frame := []byte("\x81\x84abcdping")
			_, err := conn.Write(frame)
			require.NoError(t, err)
			echoed := make([]byte, len(frame))
			_, err = io.ReadFull(br, echoed)
			require.NoError(t, err, "bytes sent after the 101 must reach the dev server and come back")
			assert.Equal(t, frame, echoed)
			assert.Equal(t, int32(1), upgrades.Load())

			client := &fasthttp.Client{}
			for i := 0; i < 3; i++ {
				status, body, err := client.GetTimeout(nil, "http://"+addr+"/workspace/logs", 5*time.Second)
				require.NoError(t, err)
				assert.Equal(t, fasthttp.StatusOK, status, "request %d", i)
				assert.Equal(t, "page", string(body), "request %d", i)
			}
		})
	}
}

// TestServeDevDashboardRefusesOtherWebSocketUpgrades pins that the dev proxy
// tunnels only the Vite client's subprotocols: any other upgrade is answered
// 400 and never reaches the dev server.
func TestServeDevDashboardRefusesOtherWebSocketUpgrades(t *testing.T) {
	for _, protocol := range []string{"", "graphql-ws", "vite-hmr-extra"} {
		t.Run("protocol="+protocol, func(t *testing.T) {
			addr, upgrades := startDevDashboardProxy(t, time.Minute)
			_, _, resp := sendWebSocketUpgrade(t, addr, "/?token=abc", protocol)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, int32(0), upgrades.Load())
		})
	}
}

// TestServeDevDashboardClosesIdleTunnels pins that a tunnelled dev WebSocket
// carrying nothing for the idle timeout is closed rather than held open.
func TestServeDevDashboardClosesIdleTunnels(t *testing.T) {
	addr, _ := startDevDashboardProxy(t, 200*time.Millisecond)
	conn, br, resp := sendWebSocketUpgrade(t, addr, "/?token=abc", "vite-hmr")
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	start := time.Now()
	_, err := br.ReadByte()
	assert.ErrorIs(t, err, io.EOF, "an idle tunnel must be closed by the proxy, not by the test's read deadline")
	assert.Less(t, time.Since(start), 2*time.Second)
}

// TestServeDevDashboardKeepsTunnelsOpenWhileOneSideTalks pins that the idle
// limit covers the whole tunnel: the Vite client's pings, which the dev server
// never answers, keep the hot-reload socket open past the idle timeout.
func TestServeDevDashboardKeepsTunnelsOpenWhileOneSideTalks(t *testing.T) {
	const idle = 300 * time.Millisecond
	addr, _ := startDevDashboardProxy(t, idle)
	conn, br, resp := sendWebSocketUpgrade(t, addr, "/?token=abc&mode=silent", "vite-hmr")
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	for elapsed := time.Duration(0); elapsed < 4*idle; elapsed += idle / 3 {
		_, err := conn.Write([]byte("\x81\x84abcdping"))
		require.NoError(t, err)
		time.Sleep(idle / 3)
	}
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(idle/3)))
	_, err := br.ReadByte()
	var netErr net.Error
	require.ErrorAs(t, err, &netErr, "a tunnel the client keeps talking on must stay open, got %v", err)
	assert.True(t, netErr.Timeout())

	// Once the client goes quiet too, the tunnel closes.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, err = br.ReadByte()
	assert.ErrorIs(t, err, io.EOF)
}

// TestServeDevDashboardClosesTheCallerWhenTheDevServerCloses pins that the
// caller's connection ends as soon as the dev server closes its side, without
// waiting for the idle timeout or the caller's next frame.
func TestServeDevDashboardClosesTheCallerWhenTheDevServerCloses(t *testing.T) {
	addr, _ := startDevDashboardProxy(t, time.Minute)
	conn, br, resp := sendWebSocketUpgrade(t, addr, "/?token=abc&mode=close", "vite-hmr")
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	start := time.Now()
	_, err := br.ReadByte()
	assert.ErrorIs(t, err, io.EOF)
	assert.Less(t, time.Since(start), 2*time.Second)
}

// TestServeDevDashboardSendsTheDevServerHostOnUpgrades pins that a tunnelled
// upgrade reaches the dev server with the dev server's own address as its Host,
// as proxied page requests do, whatever Host the caller sent.
func TestServeDevDashboardSendsTheDevServerHostOnUpgrades(t *testing.T) {
	addr, _, devAddr, upgradeHosts := startDevDashboardProxyWithHosts(t, time.Minute)
	_, _, resp := sendWebSocketUpgrade(t, addr, "/?token=abc", "vite-hmr")
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	select {
	case host := <-upgradeHosts:
		assert.Equal(t, devAddr, host)
	case <-time.After(5 * time.Second):
		t.Fatal("the dev server received no upgrade")
	}
}
