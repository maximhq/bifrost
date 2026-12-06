package server

import (
	"context"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
)

// RouteRegistrar adds a downstream edition's routes to the gateway router. It
// receives the management middleware chain and runs after every OSS route is
// registered, so an edition cannot shadow a built-in route. A registrar that
// returns no route for a path is a no-op; route conflicts are the registrar's
// to check against r.List().
type RouteRegistrar func(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware)

type bootstrapOptions struct {
	managers        Managers
	beforePlugins   func(context.Context, *BifrostHTTPServer) error
	afterPlugins    func(context.Context, *BifrostHTTPServer) error
	routeRegistrars []RouteRegistrar
}

// BootstrapOption customises boot for a downstream edition. The OSS Bootstrap
// passes no options, so its behaviour is unchanged.
type BootstrapOption func(*bootstrapOptions)

// WithManagers substitutes the Managers implementation the handlers receive,
// for an edition that wraps a method to reach other nodes or its own managers.
func WithManagers(managers Managers) BootstrapOption {
	return func(opts *bootstrapOptions) { opts.managers = managers }
}

// WithBeforePlugins runs f after the config is loaded and before any plugin is
// instantiated, for an edition that must register factories or read config
// first.
func WithBeforePlugins(f func(context.Context, *BifrostHTTPServer) error) BootstrapOption {
	return func(opts *bootstrapOptions) { opts.beforePlugins = f }
}

// WithAfterPlugins runs f after every plugin is loaded and before the bifrost
// client is built.
func WithAfterPlugins(f func(context.Context, *BifrostHTTPServer) error) BootstrapOption {
	return func(opts *bootstrapOptions) { opts.afterPlugins = f }
}

// WithRouteRegistrar adds a registrar that runs after every OSS route. It may
// be given more than once; registrars run in the order they were passed.
func WithRouteRegistrar(r RouteRegistrar) BootstrapOption {
	return func(opts *bootstrapOptions) { opts.routeRegistrars = append(opts.routeRegistrars, r) }
}

// BootstrapWith runs boot with edition options. Bootstrap remains the OSS path:
// it is BootstrapWith with no options.
func (s *BifrostHTTPServer) BootstrapWith(ctx context.Context, opts ...BootstrapOption) error {
	var options bootstrapOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	return s.bootstrap(ctx, options)
}

// registerEditionRoutes runs every registrar after the OSS route table is in
// place, with the management middleware chain.
func (s *BifrostHTTPServer) registerEditionRoutes(registrars []RouteRegistrar, middlewares ...schemas.BifrostHTTPMiddleware) {
	if len(registrars) == 0 || s.Router == nil {
		return
	}
	for _, registrar := range registrars {
		if registrar != nil {
			registrar(s.Router, middlewares...)
		}
	}
}
