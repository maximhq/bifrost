package server

import (
	"context"
	"testing"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

func TestBootstrapOptionsSetHooks(t *testing.T) {
	var opts bootstrapOptions
	before := func(context.Context, *BifrostHTTPServer) error { return nil }
	after := func(context.Context, *BifrostHTTPServer) error { return nil }
	first := func(*router.Router, ...schemas.BifrostHTTPMiddleware) {}
	second := func(*router.Router, ...schemas.BifrostHTTPMiddleware) {}

	WithBeforePlugins(before)(&opts)
	WithAfterPlugins(after)(&opts)
	WithRouteRegistrar(first)(&opts)
	WithRouteRegistrar(second)(&opts)

	if opts.beforePlugins == nil {
		t.Error("WithBeforePlugins did not set the hook")
	}
	if opts.afterPlugins == nil {
		t.Error("WithAfterPlugins did not set the hook")
	}
	if len(opts.routeRegistrars) != 2 {
		t.Fatalf("registrars = %d, want 2 in call order", len(opts.routeRegistrars))
	}
}

func TestRegisterEditionRoutes(t *testing.T) {
	r := router.New()
	s := &BifrostHTTPServer{Router: r}
	calls := 0
	s.registerEditionRoutes([]RouteRegistrar{
		func(routes *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
			calls++
			routes.GET("/edition-test", func(ctx *fasthttp.RequestCtx) {
				ctx.SetBodyString("from-edition")
			})
		},
		nil,
	})
	if calls != 1 {
		t.Fatalf("registrar called %d times, want 1 (nil registrars are skipped)", calls)
	}
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/edition-test")
	ctx.Request.Header.SetMethod("GET")
	r.Handler(ctx)
	if got := string(ctx.Response.Body()); got != "from-edition" {
		t.Fatalf("body = %q, want from-edition", got)
	}
}
