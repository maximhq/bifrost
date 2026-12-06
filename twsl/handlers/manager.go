package handlers

import (
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bifrostServer "github.com/maximhq/bifrost/transports/v2/bifrost-http/server"
	"github.com/twsl/bifrost/twsl/plugins/circuitbreaker"
	"github.com/twsl/bifrost/twsl/types"
)

// Manager makes the edition's live state follow a saved policy write. It is a
// thin handle on the built-in plugin, resolved per call so a plugin reload
// never leaves a stale reference.
type Manager struct {
	server *bifrostServer.BifrostHTTPServer
}

// NewManager builds the edition manager for a server.
func NewManager(s *bifrostServer.BifrostHTTPServer) *Manager { return &Manager{server: s} }

func (m *Manager) plugin() (*circuitbreaker.Plugin, error) {
	return lib.FindPluginAs[*circuitbreaker.Plugin](m.server.Config, circuitbreaker.PluginName)
}

// ReloadPolicies publishes a saved policy document to the plugin.
func (m *Manager) ReloadPolicies(config *types.CircuitBreakerConfig) error {
	plugin, err := m.plugin()
	if err != nil {
		return err
	}
	return plugin.Manager().ReloadPolicies(config)
}

// State returns the plugin's current circuit states for the admin API.
func (m *Manager) State() map[string]circuitbreaker.CircuitState {
	plugin, err := m.plugin()
	if err != nil {
		return map[string]circuitbreaker.CircuitState{}
	}
	return plugin.Manager().State()
}
