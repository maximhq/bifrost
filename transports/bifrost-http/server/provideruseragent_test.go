package server

import (
	"net"
	"sync/atomic"
	"testing"

	"github.com/maximhq/bifrost/core/network"
	"github.com/valyala/fasthttp"
)

// TestApplyProviderUserAgentFollowsTheSetting pins the mapping Bootstrap applies:
// disable_provider_user_agent false sends bifrost/<version> on provider requests, true
// leaves the HTTP library's default.
func TestApplyProviderUserAgentFollowsTheSetting(t *testing.T) {
	t.Cleanup(func() { network.SetProviderUserAgent("dev", true) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	// The handler runs on the server's goroutine, so the captured value is atomic.
	var got atomic.Value
	srv := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		got.Store(string(ctx.Request.Header.Peek("User-Agent")))
	}}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { _ = srv.Shutdown() })
	uri := "http://" + ln.Addr().String() + "/"

	for _, tc := range []struct {
		name     string
		disabled bool
		want     string
	}{
		{"enabled", false, "bifrost/v9.9.9"},
		{"disabled", true, "fasthttp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applyProviderUserAgent("v9.9.9", tc.disabled)
			client := &fasthttp.Client{}
			network.ApplyProviderUserAgent(client)

			got.Store("")
			req := fasthttp.AcquireRequest()
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseRequest(req)
			defer fasthttp.ReleaseResponse(resp)
			req.SetRequestURI(uri)
			if err := client.Do(req, resp); err != nil {
				t.Fatalf("request failed: %v", err)
			}
			if ua := got.Load().(string); ua != tc.want {
				t.Errorf("User-Agent = %q, want %q", ua, tc.want)
			}
		})
	}
}
