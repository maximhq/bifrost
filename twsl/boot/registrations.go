// Package boot holds the edition's load-time registrations. It is the Go
// equivalent of ui/app/twsl/lib/registrations/*: everything wires itself once,
// before the server boots, through OSS seams with no-op defaults.
package boot

import (
	"context"
	"fmt"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bifrostServer "github.com/maximhq/bifrost/transports/v2/bifrost-http/server"
	twslconfig "github.com/twsl/bifrost/twsl/config"
	twslhandlers "github.com/twsl/bifrost/twsl/handlers"
	"github.com/twsl/bifrost/twsl/migrations"
	circuitbreaker "github.com/twsl/bifrost/twsl/plugins/circuitbreaker"
	cliproxyapi "github.com/twsl/bifrost/twsl/plugins/cliproxyapi"
	editionstore "github.com/twsl/bifrost/twsl/store"
	twsltypes "github.com/twsl/bifrost/twsl/types"
)

// circuitBreakerSection is the twsl.json section holding the seed policy
// document. The plugin itself never reads twsl.json or lib.Config.
const circuitBreakerSection = "circuit_breaker"

// newCircuitBreaker adapts the edition settings and OSS handles to the plugin's
// explicit constructor. A configured store owns the document after boot;
// twsl.json seeds it only when the row is first created.
func newCircuitBreaker(ctx context.Context, cfg *lib.Config, settings *twslconfig.Config) (schemas.BasePlugin, error) {
	if cfg == nil {
		return nil, fmt.Errorf("circuit breaker factory requires the transport config")
	}
	var seed *twsltypes.CircuitBreakerConfig
	if _, ok := settings.Section(circuitBreakerSection); ok {
		seed = &twsltypes.CircuitBreakerConfig{}
		if err := settings.Decode(circuitBreakerSection, seed); err != nil {
			return nil, err
		}
		if err := twsltypes.ValidateCircuitBreakerConfig(seed); err != nil {
			return nil, err
		}
	}
	if cfg.ConfigStore != nil {
		if err := migrations.RegisterCircuitBreakerTable(ctx, cfg.ConfigStore.DB(), migrations.NoopLogger()); err != nil {
			return nil, fmt.Errorf("failed to migrate circuit breaker table: %w", err)
		}
		if seed != nil {
			if err := editionstore.Set(ctx, cfg.ConfigStore, seed); err != nil {
				return nil, fmt.Errorf("failed to sync circuit breaker policies: %w", err)
			}
		}
	}
	return circuitbreaker.Init(ctx, seed, nil, cfg.ConfigStore, cfg.LiveStore)
}

var logger = bifrost.NewDefaultLogger(schemas.LogLevelInfo)

// PluginFactory builds one edition plugin. It runs after the OSS plugins are
// loaded and before the bifrost client is built, so the plugin joins the same
// pipeline without the OSS loader knowing its name.
type PluginFactory func(ctx context.Context, cfg *lib.Config, settings *twslconfig.Config) (schemas.BasePlugin, error)

// pluginRegistration is one compiled-in edition plugin and where it runs.
type pluginRegistration struct {
	name      string
	factory   PluginFactory
	placement schemas.PluginPlacement
	order     int
}

// Edition carries the edition settings into the server's registration seams.
type Edition struct {
	Config   *twslconfig.Config
	plugins  []pluginRegistration
	cliproxy *cliproxyapi.Plugin
	server   *bifrostServer.BifrostHTTPServer
}

// New builds the edition. A nil config behaves like an absent twsl.json.
func New(cfg *twslconfig.Config) *Edition {
	if cfg == nil {
		cfg = &twslconfig.Config{}
	}
	e := &Edition{Config: cfg}
	// CLIProxyAPI adapter: compiled in, post-builtin like telemetry. Its factory
	// skips it when there is no config store or config.json disables it.
	e.register(cliproxyapi.PluginName, cliproxyapi.New, schemas.PluginPlacementPostBuiltin, 10)
	// Circuit breaker: compiled in, post-builtin like the other edition plugin.
	// Its seed policies come from the twsl.json circuit_breaker section.
	e.register(circuitbreaker.PluginName, newCircuitBreaker, schemas.PluginPlacementPostBuiltin, 11)
	return e
}

// register adds a compiled-in plugin. Placement decides the pipeline group:
// pre_builtin only when the plugin must run before governance/routing.
func (e *Edition) register(name string, factory PluginFactory, placement schemas.PluginPlacement, order int) {
	e.plugins = append(e.plugins, pluginRegistration{name: name, factory: factory, placement: placement, order: order})
}

// AfterPlugins installs the edition's plugins into the OSS config after the OSS
// plugins are loaded. It is passed to BootstrapWith(WithAfterPlugins(...)),
// which runs before the bifrost client is built, so the plugin slices Init
// receives already include them. The OSS plugin loader is untouched: it never
// sees these names. A factory may opt out at runtime; see the individual
// plugin for where it reads its settings.
func (e *Edition) AfterPlugins(ctx context.Context, s *bifrostServer.BifrostHTTPServer) error {
	e.server = s
	if len(e.plugins) == 0 {
		return nil
	}
	for _, reg := range e.plugins {
		plugin, err := reg.factory(ctx, s.Config, e.Config)
		if err != nil {
			return fmt.Errorf("edition plugin %s: %w", reg.name, err)
		}
		if plugin == nil {
			// An edition plugin may opt out for this runtime, for example when
			// the handle it needs is not configured.
			continue
		}
		if adapter, ok := plugin.(*cliproxyapi.Plugin); ok {
			e.cliproxy = adapter
		}
		if err := s.Config.ReloadPlugin(plugin); err != nil {
			return fmt.Errorf("edition plugin %s: %w", reg.name, err)
		}
		s.Config.SetPluginOrderInfo(plugin.GetName(), schemas.Ptr(reg.placement), schemas.Ptr(reg.order))
		s.Config.UpdatePluginOverallStatus(plugin.GetName(), reg.name, schemas.PluginStatusActive, nil,
			bifrostServer.InferPluginTypes(plugin))
	}
	// LoadPlugins already sorted the OSS set; re-sort so edition plugins land in
	// their placement group before bifrost.Init reads the slices.
	s.Config.SortAndRebuildPlugins()
	return nil
}

// RegisterRoutes adds the edition's own routes after the OSS route table is in
// place. It is passed to BootstrapWith(WithRouteRegistrar(...)), which runs it
// after every OSS route, so a conflict here is an edition bug rather than a
// shadowed built-in.
func (e *Edition) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	if e.cliproxy != nil {
		h, err := twslhandlers.NewCliproxyAPIHandler(e.cliproxy)
		if err != nil {
			logger.Error("cliproxyapi handler not created: %v", err)
		} else {
			h.RegisterRoutes(r, middlewares...)
		}
	}
	if e.server == nil || e.server.Config == nil {
		return
	}
	cb, err := twslhandlers.NewCircuitBreakerHandler(twslhandlers.NewManager(e.server), e.server.Config.ConfigStore)
	if err != nil {
		logger.Error("circuit breaker handler not created: %v", err)
		return
	}
	cb.RegisterRoutes(r, middlewares...)
}
