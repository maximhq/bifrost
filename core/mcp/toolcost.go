package mcp

import (
	"github.com/maximhq/bifrost/core/schemas"
)

// Send back cost for MCP tool executions. A successful call of a priced tool
// carries its client's tool_pricing price in ExtraFields.Cost (as MCPCost), set
// on a copy after the post-hooks. The conditions mirror the governance plugin's
// PostMCPHook, so the cost returned is what governance charges. executeToolCode
// is never priced itself: Code Mode adds up the costs of the tool calls its code
// made, and executeToolWithHooks attaches that total after the post-hooks.

// toolCostEnabled reports whether tool executions on ctx carry their cost.
func (m *MCPManager) toolCostEnabled(ctx *schemas.BifrostContext) bool {
	return ctx != nil && m.responseCostEnabled != nil && m.responseCostEnabled(ctx)
}

// withToolCost returns resp with its tool cost attached, or resp unchanged when
// the setting is off, reqType is not a tool execution, the tool has no price
// (code-mode tools have none), or the cost is already set. The client and
// unprefixed tool name come from resp, where the op stamped them and where
// governance reads them.
func (m *MCPManager) withToolCost(ctx *schemas.BifrostContext, reqType schemas.MCPRequestType, resp *schemas.BifrostMCPResponse) *schemas.BifrostMCPResponse {
	if resp == nil || !reqType.IsExecuteTool() || resp.ExtraFields.Cost != nil || !m.toolCostEnabled(ctx) {
		return resp
	}
	clientName, toolName := resp.ExtraFields.ClientName, resp.ExtraFields.ToolName
	if clientName == "" || toolName == "" || IsCodeModeTool(toolName) {
		return resp
	}
	client := m.GetClientByName(clientName)
	if client == nil || client.ExecutionConfig == nil {
		return resp
	}
	price := client.ExecutionConfig.ToolPricing[toolName]
	if price <= 0 {
		return resp
	}
	cost := &schemas.BifrostCost{
		AdditionalCost:        price,
		AdditionalCostDetails: &schemas.AdditionalCostDetails{MCPCost: price},
		TotalCost:             price,
	}
	return resp.WithCost(cost)
}

// captureToolCost hands a direct tool call's cost to the capture its caller
// installed on ctx (see schemas.MCPToolCostCapture), whose public result is
// only the tool message. Nothing is written when there is no capture.
func captureToolCost(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse) {
	if capture := toolCostCapture(ctx); capture != nil && resp != nil {
		capture.Cost = resp.ExtraFields.Cost
	}
}

// toolCostCapture returns the capture a direct tool caller installed on ctx, or nil.
func toolCostCapture(ctx *schemas.BifrostContext) *schemas.MCPToolCostCapture {
	if ctx == nil {
		return nil
	}
	capture, _ := ctx.Value(schemas.BifrostContextKeyMCPToolCostCapture).(*schemas.MCPToolCostCapture)
	return capture
}
