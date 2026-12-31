package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/valyala/fasthttp"
)

func TestUIHandler_LiveMediaPermissions(t *testing.T) {
	h := newUIHandler(t, nil, "/gateway")
	handler := SecurityHeadersMiddleware()(h.serveDashboard)
	for _, tc := range []struct {
		path   string
		allow  bool
		status int
	}{
		{"/workspace/live", true, 200},
		{"/workspace/live/", true, 200},
		{"/workspace/live?foo=bar", true, 200},
		{"/", false, 200},
		{"/workspace/logs", false, 200},
		{"/workspace/livestream", false, 200},
		{"/assets/index-abc.js", false, 200},
		{"/api/not-found", false, 404},
	} {
		t.Run(tc.path, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(tc.path)
			handler(ctx)
			assert.Equal(t, tc.status, ctx.Response.StatusCode())
			policy := "camera=(), microphone=(), geolocation=()"
			if tc.allow {
				policy = "camera=(self), microphone=(self), geolocation=()"
			}
			assert.Equal(t, policy, string(ctx.Response.Header.Peek("Permissions-Policy")))
			assert.Equal(t, "DENY", string(ctx.Response.Header.Peek("X-Frame-Options")))
			assert.Equal(t, "frame-ancestors 'none'", string(ctx.Response.Header.Peek("Content-Security-Policy")))
			assert.Equal(t, "nosniff", string(ctx.Response.Header.Peek("X-Content-Type-Options")))
		})
	}
}

func TestLivePlaygroundPermissionsOnlyHTMLSuccess(t *testing.T) {
	for _, tc := range []struct {
		contentType string
		status      int
	}{
		{"application/json", fasthttp.StatusOK},
		{"text/html; charset=utf-8", fasthttp.StatusNotFound},
	} {
		ctx := &fasthttp.RequestCtx{}
		applySecurityHeaders(ctx)
		ctx.SetStatusCode(tc.status)
		ctx.SetContentType(tc.contentType)
		applyLivePlaygroundPermissions(ctx)
		assert.Equal(t, "camera=(), microphone=(), geolocation=()", string(ctx.Response.Header.Peek("Permissions-Policy")))
	}
}
