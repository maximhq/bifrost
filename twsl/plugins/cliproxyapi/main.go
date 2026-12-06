// Package cliproxyapi rebuilds the CLIProxyAPI v8 management routes that T3 Code calls,
// using Bifrost's own governance data. The transport registers the paths; this plugin
// owns the response shapes and the mapping from Bifrost state.
package cliproxyapi

import (
	"fmt"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
)

// PluginName is the built-in plugin name used in config.json and the plugins API.
const PluginName = "cliproxyapi"

// RouteGroup is the internal route namespace. The paths it serves are v8 paths;
// the adapter itself is versioned as v1 so a future CPA wire change can be added
// alongside it without changing the public paths.
const RouteGroup = "v1"

const (
	RouteCredentials      = "/v8/management/credentials"
	RouteCredentialModels = "/v8/management/credentials/models"
	RouteAPICall          = "/v8/management/requests/api-call"
	RouteCooldownReset    = "/v8/management/routing/cooldown/reset"

	// v0 aliases keep stock T3 Code working: it builds /v0/management URLs
	// itself and has no setting to switch to the v8 paths.
	RouteV0AuthFiles      = "/v0/management/auth-files"
	RouteV0AuthFileModels = "/v0/management/auth-files/models"
	RouteV0APICall        = "/v0/management/api-call"
	RouteV0ResetQuota     = "/v0/management/reset-quota"
)

// Route is one adapted management route, named under RouteGroup.
type Route struct {
	Name   string
	Method string
	Path   string
}

// Routes lists every route this adapter supplies. The transport registers the same
// paths; this list is the single source of truth for their internal names.
var Routes = []Route{
	{RouteGroup + ".credentials", "GET", RouteCredentials},
	{RouteGroup + ".credentialModels", "GET", RouteCredentialModels},
	{RouteGroup + ".apiCall", "POST", RouteAPICall},
	{RouteGroup + ".cooldownReset", "POST", RouteCooldownReset},
	{RouteGroup + ".authFiles", "GET", RouteV0AuthFiles},
	{RouteGroup + ".authFileModels", "GET", RouteV0AuthFileModels},
	{RouteGroup + ".legacyAPICall", "POST", RouteV0APICall},
	{RouteGroup + ".resetQuota", "POST", RouteV0ResetQuota},
}

// Config is intentionally empty: the adapter reads only Bifrost state, so there are
// no operator-supplied values to configure. It is still a struct so config.json can
// enable the plugin with an empty object.
type Config struct{}

// Plugin is the built-in adapter. It keeps only long-lived handles; every request
// reads its data from the config store and model catalog.
type Plugin struct {
	config  *Config
	logger  schemas.Logger
	store   configstore.ConfigStore
	catalog *modelcatalog.ModelCatalog
}

var _ schemas.BasePlugin = (*Plugin)(nil)

// Init builds the adapter. A config store is required because every route reads
// governance state; the model catalog is optional and only backs the models route.
func Init(config *Config, logger schemas.Logger, store configstore.ConfigStore, catalog *modelcatalog.ModelCatalog) (*Plugin, error) {
	if config == nil {
		config = &Config{}
	}
	if logger == nil {
		return nil, fmt.Errorf("%s plugin: logger is required", PluginName)
	}
	if store == nil {
		return nil, fmt.Errorf("%s plugin: config store is required", PluginName)
	}
	return &Plugin{config: config, logger: logger, store: store, catalog: catalog}, nil
}

// GetName implements schemas.BasePlugin.
func (p *Plugin) GetName() string { return PluginName }

// Cleanup implements schemas.BasePlugin. The adapter holds no background resources.
func (p *Plugin) Cleanup() error { return nil }
