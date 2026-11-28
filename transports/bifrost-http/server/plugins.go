package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	dynamicPlugins "github.com/maximhq/bifrost/framework/plugins"
	"github.com/maximhq/bifrost/plugins/compat"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/plugins/maxim"
	"github.com/maximhq/bifrost/plugins/modelcatalogresolver"
	"github.com/maximhq/bifrost/plugins/otel"
	"github.com/maximhq/bifrost/plugins/prompts"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/semanticcache"
	"github.com/maximhq/bifrost/plugins/telemetry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
)

// InferPluginTypes determines which interface types a plugin implements
func InferPluginTypes(plugin schemas.BasePlugin) []schemas.PluginType {
	var types []schemas.PluginType
	if _, ok := schemas.AsLLMPlugin(plugin); ok {
		types = append(types, schemas.PluginTypeLLM)
	}
	if _, ok := schemas.AsMCPPlugin(plugin); ok {
		types = append(types, schemas.PluginTypeMCP)
	}
	if _, ok := schemas.AsA2APlugin(plugin); ok {
		types = append(types, schemas.PluginTypeA2A)
	}
	if _, ok := schemas.AsRelayPlugin(plugin); ok {
		types = append(types, schemas.PluginTypeRelay)
	}
	if _, ok := schemas.AsHTTPTransportPlugin(plugin); ok {
		types = append(types, schemas.PluginTypeHTTP)
	}
	return types
}

// Single-plugin methods used plugin create/update

// InstantiatePlugin creates a plugin instance but does NOT register it
// Registration is done separately via Config.RegisterPlugin()
func InstantiatePlugin(ctx context.Context, name string, path *string, pluginConfig any, bifrostConfig *lib.Config) (schemas.BasePlugin, error) {
	var source *schemas.PluginSource
	if path != nil {
		source = &schemas.PluginSource{Path: path}
	}
	return InstantiatePluginFromSource(ctx, name, source, pluginConfig, bifrostConfig)
}

// InstantiatePluginFromSource is InstantiatePlugin for any custom plugin source: a Go .so or a
// Starlark script. A nil source is a built-in plugin, found by name.
func InstantiatePluginFromSource(ctx context.Context, name string, source *schemas.PluginSource, pluginConfig any, bifrostConfig *lib.Config) (schemas.BasePlugin, error) {
	if source != nil {
		return loadCustomPlugin(ctx, name, source, pluginConfig, bifrostConfig)
	}
	return loadBuiltinPlugin(ctx, name, pluginConfig, bifrostConfig)
}

// mergeCustomLabels unions the two sources of extra Prometheus label names, preserving
// order and dropping duplicates. Both client_config.prometheus_labels and the telemetry
// plugin's custom_labels name extra labels, so setting one must not silently drop the
// other; only the client list used to be read, and custom_labels was accepted and
// ignored. The result is freshly allocated so neither input's spare capacity is written.
func mergeCustomLabels(clientLabels, pluginLabels []string) []string {
	if len(clientLabels) == 0 && len(pluginLabels) == 0 {
		return nil
	}
	out := make([]string, 0, len(clientLabels)+len(pluginLabels))
	seen := make(map[string]struct{}, len(clientLabels)+len(pluginLabels))
	for _, label := range append(append([]string(nil), clientLabels...), pluginLabels...) {
		if label == "" {
			continue
		}
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		out = append(out, label)
	}
	return out
}

// loggingPluginConfig decodes the logging plugin config and sets the fields that come from logs_store. A reload decodes
// the stored plugin config, which does not carry them, so they are set on every load rather than only at startup.
func loggingPluginConfig(pluginConfig any, bifrostConfig *lib.Config) (*logging.Config, error) {
	loggingConfig, err := MarshalPluginConfig[logging.Config](pluginConfig)
	if err != nil {
		return nil, err
	}
	if loggingConfig != nil {
		loggingConfig.ObjectStorageEnabled = bifrostConfig.LogsStoreConfig != nil &&
			bifrostConfig.LogsStoreConfig.ObjectStorage != nil
		loggingConfig.CaptureClientIP = bifrostConfig.ShouldCaptureClientIP()
	}
	return loggingConfig, nil
}

// loadBuiltinPlugin instantiates a built-in plugin by name
func loadBuiltinPlugin(ctx context.Context, name string, pluginConfig any, bifrostConfig *lib.Config) (schemas.BasePlugin, error) {
	switch name {
	case telemetry.PluginName:
		telConfig := &telemetry.Config{}
		var pluginCustomLabels []string
		// Merge persisted config if provided.
		if pluginConfig != nil {
			extraConfig, err := MarshalPluginConfig[telemetry.Config](pluginConfig)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal telemetry plugin config: %w", err)
			}
			if extraConfig != nil {
				if extraConfig.PushGateway != nil {
					telConfig.PushGateway = extraConfig.PushGateway
				}
				if extraConfig.MetricsEnabled != nil {
					telConfig.MetricsEnabled = extraConfig.MetricsEnabled
				}
				if extraConfig.OverheadBreakdownEnabled != nil {
					telConfig.OverheadBreakdownEnabled = extraConfig.OverheadBreakdownEnabled
				}
				if extraConfig.UserLabelsEnabled != nil {
					telConfig.UserLabelsEnabled = extraConfig.UserLabelsEnabled
				}
				if extraConfig.VirtualKeyLabelsEnabled != nil {
					telConfig.VirtualKeyLabelsEnabled = extraConfig.VirtualKeyLabelsEnabled
				}
				pluginCustomLabels = extraConfig.CustomLabels
			}
		}
		telConfig.CustomLabels = mergeCustomLabels(bifrostConfig.ClientSettings().PrometheusLabels, pluginCustomLabels)
		return telemetry.Init(telConfig, bifrostConfig.ModelCatalog, logger)

	case prompts.PluginName:
		return prompts.Init(ctx, bifrostConfig.ConfigStore, bifrostConfig.LiveStore, logger)

	case logging.PluginName:
		loggingConfig, err := loggingPluginConfig(pluginConfig, bifrostConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal logging plugin config: %w", err)
		}
		return logging.Init(ctx, loggingConfig, logger, bifrostConfig.LogsStore,
			bifrostConfig.ConfigStore, bifrostConfig.LiveStore, bifrostConfig.ModelCatalog, bifrostConfig.MCPCatalog)

	case governance.PluginName:
		governanceConfig, err := MarshalPluginConfig[governance.Config](pluginConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal governance plugin config: %w", err)
		}
		// A copy, so the caller's config is left as it was; the log timestamp precision is always
		// the transport's log store's.
		withPrecision := *governanceConfig
		withPrecision.LogTimestampPrecision = GovernanceLogTimestampPrecision(bifrostConfig)
		governancePlugin, err := governance.Init(ctx, &withPrecision, logger, bifrostConfig.ConfigStore,
			bifrostConfig.LiveStore, bifrostConfig.ModelCatalog, bifrostConfig.MCPCatalog)
		if err != nil {
			return nil, err
		}
		governancePlugin.StartResetWorkers(ctx)
		return governancePlugin, nil

	case routing.PluginName:
		routingConfig, err := MarshalPluginConfig[routing.Config](pluginConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal routing plugin config: %w", err)
		}
		if routingConfig == nil {
			routingConfig = &routing.Config{}
		}
		// Session complexity state uses the same shared session table as
		// core session routing, and warm coordination its own shared table.
		// Both fields are runtime-only and never persisted in plugin
		// configuration.
		routingConfig.Sessions = bifrostConfig.SharedTables.Sessions
		routingConfig.Warm = bifrostConfig.SharedTables.Warm
		// Model router conditions read the virtual key and its live budget/rate-limit usage, so the
		// governance plugin must already be registered when this runs.
		governancePlugin, err := lib.FindPluginAs[governance.BaseGovernancePlugin](bifrostConfig, governancePluginNameFromContext(ctx))
		if err != nil {
			return nil, fmt.Errorf("routing plugin requires the governance plugin: %w", err)
		}
		return routing.Init(ctx, routingConfig, logger, bifrostConfig.ConfigStore, bifrostConfig.LiveStore, governancePlugin)

	case maxim.PluginName:
		maximConfig, err := MarshalPluginConfig[maxim.Config](pluginConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal maxim plugin config: %w", err)
		}
		return maxim.Init(maximConfig, logger)

	case semanticcache.PluginName:
		semanticConfig, err := MarshalPluginConfig[semanticcache.Config](pluginConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal semantic cache plugin config: %w", err)
		}
		return semanticcache.Init(ctx, semanticConfig, logger, bifrostConfig.VectorStore)

	case otel.PluginName:
		otelConfig, err := MarshalPluginConfig[otel.Config](pluginConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal otel plugin config: %w", err)
		}
		return otel.Init(ctx, otelConfig, logger, bifrostConfig.ModelCatalog, handlers.GetVersion())

	case compat.PluginName:
		compatConfig, err := MarshalPluginConfig[compat.Config](pluginConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal compat plugin config: %w", err)
		}
		return compat.Init(*compatConfig, logger, bifrostConfig.ModelCatalog)

	case modelcatalogresolver.PluginName:
		return modelcatalogresolver.Init(bifrostConfig.ModelCatalog, logger)

	default:
		return nil, fmt.Errorf("unknown built-in plugin: %s", name)
	}
}

// loadCustomPlugin loads a custom plugin: a Go plugin from a shared object, or a Starlark script.
func loadCustomPlugin(ctx context.Context, name string, source *schemas.PluginSource, pluginConfig any, bifrostConfig *lib.Config) (schemas.BasePlugin, error) {
	if err := source.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", lib.ErrInvalidPluginConfig, err)
	}
	if source.Kind() == schemas.CustomPluginTypeStarlark {
		if bifrostConfig.StarlarkLoader == nil {
			return nil, fmt.Errorf("starlark plugins are not available")
		}
		if source.Path != nil {
			logger.Info("loading starlark plugin %s from %s", name, dynamicPlugins.RedactPluginURL(*source.Path))
		} else {
			logger.Info("loading starlark plugin %s from its inline source", name)
		}
		plugin, err := bifrostConfig.StarlarkLoader.Load(dynamicPlugins.StarlarkPluginConfig{
			Name:   name,
			Source: source.Source,
			Path:   source.Path,
			SHA256: source.SHA256,
			Config: pluginConfig,
			Limits: source.StarlarkLimits,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to load starlark plugin: %w", err)
		}
		return plugin, nil
	}
	logger.Info("loading custom plugin from path %s", dynamicPlugins.RedactPluginURL(*source.Path))

	plugin, err := bifrostConfig.PluginLoader.LoadPlugin(*source.Path, pluginConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to load custom plugin: %w", err)
	}
	return plugin, nil
}

// LoadPlugins loads the plugins for the server.
func (s *BifrostHTTPServer) LoadPlugins(ctx context.Context) error {
	// Load built-in plugins first (order matters)
	if err := s.loadBuiltinPlugins(ctx); err != nil {
		return err
	}
	// Load custom plugins from config
	if err := s.loadCustomPlugins(ctx); err != nil {
		return err
	}
	// Sort all plugins by placement group and order
	s.Config.SortAndRebuildPlugins()
	return nil
}

// getPluginConfig returns the saved plugin called name, as the live store holds it, or nil when no
// plugin by that name is saved.
func (s *BifrostHTTPServer) getPluginConfig(name string) *registry.Plugin {
	if s.Config.LiveStore == nil {
		return nil
	}
	plugin, ok := s.Config.LiveStore.Collections.Plugins.Get(name)
	if !ok {
		return nil
	}
	return plugin
}

// SavedPlugins returns every saved plugin the live store holds, in the order they were saved in
// (registry.Plugin.Position), which is the order boot loads them in.
func (s *BifrostHTTPServer) SavedPlugins() []*registry.Plugin {
	if s.Config.LiveStore == nil {
		return nil
	}
	var out []*registry.Plugin
	s.Config.LiveStore.Collections.Plugins.Range(func(p *registry.Plugin) bool {
		out = append(out, p)
		return true
	})
	slices.SortFunc(out, func(a, b *registry.Plugin) int {
		return cmp.Or(cmp.Compare(a.Position, b.Position), strings.Compare(a.Name, b.Name))
	})
	return out
}

// ValidatePlugin implements handlers.PluginManager: it checks a plugin's config before it is saved,
// as config.json's plugins are checked. An enabled semantic_cache plugin's config is validated (see
// semanticCacheConfig); a disabled plugin is never loaded, so its config is not checked. A refused
// config wraps lib.ErrInvalidPluginConfig.
func (s *BifrostHTTPServer) ValidatePlugin(name string, enabled bool, config map[string]any) error {
	if !enabled || name != semanticcache.PluginName {
		return nil
	}
	_, err := s.semanticCacheConfig(config)
	return err
}

// semanticCacheConfig returns a copy of a semantic_cache plugin's config, validated and normalized
// as config.json's is (a direct-only cache drops its embedding settings), so the config it was given,
// which can be a record memory holds, is never changed. A refused config wraps
// lib.ErrInvalidPluginConfig.
func (s *BifrostHTTPServer) semanticCacheConfig(config any) (any, error) {
	if m, ok := config.(map[string]any); ok {
		config = maps.Clone(m)
	}
	if err := s.Config.ValidateSemanticCacheConfig(&schemas.PluginConfig{Name: semanticcache.PluginName, Config: config}); err != nil {
		return nil, fmt.Errorf("%w: %w", lib.ErrInvalidPluginConfig, err)
	}
	return config, nil
}

// IsFixedBuiltinPlugin implements handlers.PluginManager: the built-in plugins Bifrost configures
// itself, which the plugins API may not create, change or delete.
func (s *BifrostHTTPServer) IsFixedBuiltinPlugin(name string) bool {
	return lib.IsFixedBuiltinPlugin(name)
}

// loadBuiltinPlugins loads required built-in plugins in specific order
func (s *BifrostHTTPServer) loadBuiltinPlugins(ctx context.Context) error {
	builtinPlacement := schemas.Ptr(schemas.PluginPlacementBuiltin)

	// 1. Telemetry (always first - tracks everything).
	// Default-on: absent PluginConfig entry is treated as enabled, matching pre-#3269 behavior
	// so upgraders don't silently lose /metrics. Only an explicit Enabled=false disables it.
	telemetryPluginConfig := s.getPluginConfig(telemetry.PluginName)
	var pluginConfig any
	if telemetryPluginConfig != nil {
		pluginConfig = telemetryPluginConfig.Config
	}
	if telemetryPluginConfig == nil || telemetryPluginConfig.Enabled {
		s.registerPluginWithStatus(ctx, telemetry.PluginName, nil, pluginConfig, false)
	} else {
		s.markPluginDisabled(telemetry.PluginName)
	}
	s.Config.SetPluginOrderInfo(telemetry.PluginName, builtinPlacement, schemas.Ptr(1))

	// 2. Prompts (requires config store for prompt repository; disabled in enterprise)
	if s.Config.ConfigStore != nil && ctx.Value(schemas.BifrostContextKeyIsEnterprise) == nil {
		s.registerPluginWithStatus(ctx, prompts.PluginName, nil, nil, false)
	} else {
		s.markPluginDisabled(prompts.PluginName)
	}
	s.Config.SetPluginOrderInfo(prompts.PluginName, builtinPlacement, schemas.Ptr(2))

	// 3. Logging (if enabled)
	if enableLogging := s.Config.ClientSettings().EnableLogging; (enableLogging == nil || *enableLogging) && s.Config.LogsStore != nil {
		config := &logging.Config{}
		if s.Config.LogsStoreConfig != nil {
			config.Writer = s.Config.LogsStoreConfig.Writer
			config.CaptureClientIP = s.Config.LogsStoreConfig.CaptureClientIP
		}
		s.registerPluginWithStatus(ctx, logging.PluginName, nil, config, false)
	} else {
		s.markPluginDisabled(logging.PluginName)
	}
	s.Config.SetPluginOrderInfo(logging.PluginName, builtinPlacement, schemas.Ptr(3))

	// 4. Governance (if enabled and not enterprise)
	if ctx.Value(schemas.BifrostContextKeyIsEnterprise) == nil {
		s.registerPluginWithStatus(ctx, governance.PluginName, nil, &governance.Config{}, false)
	} else {
		s.markPluginDisabled(governance.PluginName)
	}
	s.Config.SetPluginOrderInfo(governance.PluginName, builtinPlacement, schemas.Ptr(4))

	// 5. Model routers. Runs after governance so router conditions evaluate against a fully
	// stamped context, and drives the rest of the routing pipeline itself: it publishes the
	// virtual key's provider allowlist and load balances its providers once a router has decided.
	if s.Config.IsPluginLoaded(s.getGovernancePluginName()) {
		s.registerPluginWithStatus(ctx, routing.PluginName, nil, &routing.Config{}, false)
	} else {
		s.markPluginDisabled(routing.PluginName)
	}
	s.Config.SetPluginOrderInfo(routing.PluginName, builtinPlacement, schemas.Ptr(5))

	// 6. OTEL (if a plugin is saved for it)
	otelConfig := s.getPluginConfig(otel.PluginName)
	if otelConfig != nil && otelConfig.Enabled {
		s.registerPluginWithStatus(ctx, otel.PluginName, nil, otelConfig.Config, false)
	} else {
		s.markPluginDisabled(otel.PluginName)
	}
	s.Config.SetPluginOrderInfo(otel.PluginName, builtinPlacement, schemas.Ptr(6))

	// 7. Semantic Cache (if a plugin is saved for it)
	semanticCacheRecord := s.getPluginConfig(semanticcache.PluginName)
	if semanticCacheRecord != nil && semanticCacheRecord.Enabled {
		cacheConfig, err := s.semanticCacheConfig(semanticCacheRecord.Config)
		if err != nil {
			logger.Warn("failed to validate semantic cache config: %v", err)
			cacheConfig = semanticCacheRecord.Config
		}
		s.registerPluginWithStatus(ctx, semanticcache.PluginName, nil, cacheConfig, false)
	} else {
		s.markPluginDisabled(semanticcache.PluginName)
	}
	s.Config.SetPluginOrderInfo(semanticcache.PluginName, builtinPlacement, schemas.Ptr(7))

	// 8. Compat (if any compat feature is enabled in ClientConfig)
	s.registerPluginWithStatus(ctx, compat.PluginName, nil, new(compat.Config(s.Config.ClientSettings().Compat)), false)
	s.Config.SetPluginOrderInfo(compat.PluginName, builtinPlacement, schemas.Ptr(8))

	// 9. Maxim (if a plugin is saved for it)
	maximConfig := s.getPluginConfig(maxim.PluginName)
	if maximConfig != nil && maximConfig.Enabled {
		s.registerPluginWithStatus(ctx, maxim.PluginName, nil, maximConfig.Config, false)
	} else {
		s.markPluginDisabled(maxim.PluginName)
	}
	s.Config.SetPluginOrderInfo(maxim.PluginName, builtinPlacement, schemas.Ptr(9))

	// 10. ModelCatalogResolver (last routing layer — fills req.Provider from catalog only when
	// no earlier routing plugin (model routers, governance VK LB, enterprise LB)
	// already set one. Router conditions can still match on provider == "" because this runs last.
	// Requires a model catalog; only register when one is configured.
	if s.Config.ModelCatalog != nil {
		s.registerPluginWithStatus(ctx, modelcatalogresolver.PluginName, nil, nil, false)
	} else {
		s.markPluginDisabled(modelcatalogresolver.PluginName)
	}
	// Place it in post_builtin with a max order so it runs after every other routing plugin,
	// including post_builtin ones like the enterprise load balancer (which would otherwise run
	// after this builtin and never get a chance to pick the provider first).
	s.Config.SetPluginOrderInfo(modelcatalogresolver.PluginName, schemas.Ptr(schemas.PluginPlacementPostBuiltin), schemas.Ptr(math.MaxInt))

	return nil
}

// loadCustomPlugins loads the saved plugins that are not built in, in the order they were saved in.
func (s *BifrostHTTPServer) loadCustomPlugins(ctx context.Context) error {
	for _, cfg := range s.SavedPlugins() {
		// Skip built-ins (already loaded)
		if lib.IsBuiltinPlugin(cfg.Name) {
			continue
		}
		// Handle disabled plugins
		source := cfg.CustomSource()
		if !cfg.Enabled {
			// For Go plugins with a path, verify to get the real plugin name. A Starlark
			// plugin's name is its configured one, and a disabled script is neither fetched
			// nor run.
			if source != nil && source.Kind() == schemas.CustomPluginTypeGo && cfg.Path != nil {
				pluginName, err := s.Config.PluginLoader.VerifyBasePlugin(*cfg.Path)
				if err != nil {
					logger.Error("failed to verify disabled plugin %s: %v", cfg.Name, err)
					continue
				}
				// Store plugin status without instantiating (no Init() call, no resource usage)
				// Note: We can't determine types without instantiating, so pass empty slice
				s.Config.UpdatePluginOverallStatus(pluginName, cfg.Name, schemas.PluginStatusDisabled,
					[]string{fmt.Sprintf("plugin %s is disabled", cfg.Name)}, []schemas.PluginType{})
			} else {
				// Built-in plugin - use cfg.Name directly
				s.Config.UpdatePluginOverallStatus(cfg.Name, cfg.Name, schemas.PluginStatusDisabled,
					[]string{fmt.Sprintf("plugin %s is disabled", cfg.Name)}, []schemas.PluginType{})
			}
			continue
		}

		// Plugin is enabled - instantiate it
		plugin, err := InstantiatePluginFromSource(ctx, cfg.Name, source, cfg.Config, s.Config)
		if err != nil {
			// Skip enterprise plugins silently
			if slices.Contains(enterprisePlugins, cfg.Name) {
				continue
			}
			logger.Error("failed to load plugin %s: %v", cfg.Name, err)
			// Use cfg.Name since plugin may be nil when InstantiatePlugin returns an error
			s.Config.UpdatePluginOverallStatus(cfg.Name, cfg.Name, schemas.PluginStatusError,
				[]string{fmt.Sprintf("error loading plugin %s: %v", cfg.Name, err)}, []schemas.PluginType{})
			continue
		}

		// Ensure plugin is not nil before using it (defensive check)
		if plugin == nil {
			logger.Error("plugin %s instantiated but returned nil", cfg.Name)
			s.Config.UpdatePluginOverallStatus(cfg.Name, cfg.Name, schemas.PluginStatusError,
				[]string{fmt.Sprintf("plugin %s instantiated but returned nil", cfg.Name)}, []schemas.PluginType{})
			continue
		}

		// Register enabled plugin and mark as active
		s.Config.ReloadPlugin(plugin)
		s.Config.SetPluginOrderInfo(plugin.GetName(), cfg.Placement, cfg.Order)
		s.Config.UpdatePluginOverallStatus(plugin.GetName(), cfg.Name, schemas.PluginStatusActive,
			[]string{fmt.Sprintf("plugin %s initialized successfully", cfg.Name)}, InferPluginTypes(plugin))
	}
	return nil
}

// inCorePipeline reports whether core holds plugin in one of its pipelines. Core calls Cleanup on
// such a plugin itself when it replaces or removes it.
func inCorePipeline(plugin schemas.BasePlugin) bool {
	for _, kind := range InferPluginTypes(plugin) {
		switch kind {
		case schemas.PluginTypeLLM, schemas.PluginTypeMCP, schemas.PluginTypeA2A, schemas.PluginTypeRelay:
			return true
		}
	}
	return false
}

// cleanupOutsideCore calls Cleanup on a plugin that has left the registry when no core pipeline
// held it, as with an HTTP-only or observability-only plugin; core cleans up the others.
func cleanupOutsideCore(plugin schemas.BasePlugin) {
	if plugin == nil || inCorePipeline(plugin) {
		return
	}
	if err := plugin.Cleanup(); err != nil {
		logger.Warn("failed to clean up plugin %s: %v", plugin.GetName(), err)
	}
}

// cleanupPluginsOutsideCore calls Cleanup at shutdown on every registered plugin that core's own
// shutdown leaves alone: core cleans up the plugins in its pipelines.
func (s *BifrostHTTPServer) cleanupPluginsOutsideCore() {
	plugins := s.Config.BasePlugins.Load()
	if plugins == nil {
		return
	}
	for _, plugin := range *plugins {
		if inCorePipeline(plugin) {
			continue
		}
		if err := plugin.Cleanup(); err != nil {
			logger.Warn("failed to clean up plugin %s: %v", plugin.GetName(), err)
		}
	}
}
