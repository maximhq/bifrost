package cliproxyapi

import (
	"context"
	"fmt"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/server"
	twslconfig "github.com/twsl/bifrost/twsl/config"
)

// New builds the adapter from the handles the edition server already owns. It
// has the boot.PluginFactory signature so the edition registers it as a
// compiled-in plugin without touching the OSS plugin switch.
//
// A config store is required for every route, so a gateway without one skips
// the adapter entirely. An explicit config.json entry with enabled=false also
// skips it; an absent entry leaves it on.
func New(_ context.Context, cfg *lib.Config, _ *twslconfig.Config) (schemas.BasePlugin, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%s plugin: config is required", PluginName)
	}
	var configValue any
	for _, entry := range cfg.PluginConfigs {
		if entry == nil || entry.Name != PluginName {
			continue
		}
		if !entry.Enabled {
			return nil, nil
		}
		configValue = entry.Config
	}
	if cfg.ConfigStore == nil {
		return nil, nil
	}
	pluginConfig, err := server.MarshalPluginConfig[Config](configValue)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal %s plugin config: %w", PluginName, err)
	}
	return Init(pluginConfig, bifrost.NewDefaultLogger(schemas.LogLevelInfo), cfg.ConfigStore, cfg.ModelCatalog)
}
