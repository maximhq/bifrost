package handlers

import (
	"strings"

	"github.com/valyala/fasthttp"
)

// isLivePlaygroundPath matches the document route, not its assets or API paths.
// 只匹配 Live 体验页面文档，不匹配静态资源和 API 路由。
func isLivePlaygroundPath(path string) bool {
	return path == "/workspace/live" || path == "/workspace/live/"
}

// applyLivePlaygroundPermissions overrides only the successful Live HTML document.
// Same-origin media requests still require explicit browser and OS permission;
// geolocation and all other security headers remain unchanged.
// 仅覆盖成功返回的 Live HTML 文档；同源页面仍需用户和操作系统授权，
// 地理位置以及其它原有安全响应头保持不变。
func applyLivePlaygroundPermissions(ctx *fasthttp.RequestCtx) {
	if ctx.Response.StatusCode() == fasthttp.StatusOK && strings.HasPrefix(string(ctx.Response.Header.ContentType()), "text/html") {
		ctx.Response.Header.Set("Permissions-Policy", "camera=(self), microphone=(self), geolocation=()")
	}
}
