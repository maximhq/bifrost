// Package mcpattach lets core's own test packages run a client over an MCP manager they built and
// configured themselves. A client builds its MCP manager from BifrostConfig and its public API never
// takes one; this package is internal to core, so only code under core/ can import it.
package mcpattach

import (
	"errors"

	"github.com/maximhq/bifrost/core/mcp"
)

// attach is the client's own attach, which core registers when it loads. It takes the client as
// any because core imports this package, so this package cannot name core's client type.
var attach func(client any, manager *mcp.MCPManager) error

// Register installs core's attach. Core calls it once, when it loads.
func Register(fn func(client any, manager *mcp.MCPManager) error) {
	attach = fn
}

// Attach runs client, a *bifrost.Bifrost, over manager: its MCP methods reach manager from then on.
func Attach(client any, manager *mcp.MCPManager) error {
	if attach == nil {
		return errors.New("mcpattach: core has not registered its attach")
	}
	return attach(client, manager)
}
