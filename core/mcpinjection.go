package bifrost

import "github.com/maximhq/bifrost/core/schemas"

// HasMCPToolsToInject reports whether a chat or responses request carrying ctx
// would get MCP tools injected by core, the way an HTTP request does. A transport
// that can forward a request without core's injection (a native WebSocket
// upstream, which sends the client's event as written) routes such a turn through
// core instead, so the model sees the injected tools and the agent loop can
// auto-execute them. False when MCP is not configured.
func (bifrost *Bifrost) HasMCPToolsToInject(ctx *schemas.BifrostContext) bool {
	if bifrost.mcpManager == nil {
		return false
	}
	return bifrost.mcpManager.HasInjectableTools(ctx)
}
