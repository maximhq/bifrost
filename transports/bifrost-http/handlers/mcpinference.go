package handlers

import (
	"strings"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

type MCPInferenceHandler struct {
	client *bifrost.Bifrost
	config *lib.Config
}

// NewMCPInferenceHandler creates a new MCP inference handler instance. client and config are
// required.
func NewMCPInferenceHandler(client *bifrost.Bifrost, config *lib.Config) (*MCPInferenceHandler, error) {
	if client == nil {
		return nil, MissingDependency("mcp inference", "client")
	}
	if config == nil {
		return nil, MissingDependency("mcp inference", "config")
	}
	return &MCPInferenceHandler{
		client: client,
		config: config,
	}, nil
}

// RegisterRoutes registers the MCP inference routes
func (h *MCPInferenceHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.POST("/v1/mcp/tool/execute", lib.ChainMiddlewares(h.executeTool, middlewares...))
}

// AuthenticationRefusalMiddleware records tool executions refused for their credentials by
// the authentication before this handler, as MCP Logs rows with operation spans and metrics.
// It belongs at the point in the chain where authentication starts. The handler has no
// authentication of its own: once it runs, a refusal comes from the plugin pipeline, which
// records it itself.
func (h *MCPInferenceHandler) AuthenticationRefusalMiddleware() schemas.BifrostHTTPMiddleware {
	return authenticationRefusalObserver(func(ctx *fasthttp.RequestCtx, refusal schemas.AuthenticationRefusal) {
		var toolName string
		switch strings.ToLower(string(ctx.QueryArgs().Peek("format"))) {
		case "chat", "":
			toolName = gjson.GetBytes(refusalBody(ctx), "function.name").Str
		case "responses":
			toolName = gjson.GetBytes(refusalBody(ctx), "name").Str
		}
		if toolName == "" {
			return
		}
		h.client.RecordMCPAuthenticationRefusal(httpAuthenticationRefusalContext(ctx), toolName, refusal)
	})
}

// executeTool handles POST /v1/mcp/tool/execute - Execute MCP tool
func (h *MCPInferenceHandler) executeTool(ctx *fasthttp.RequestCtx) {
	markAuthenticationAdmitted(ctx)
	// Check format query parameter
	format := strings.ToLower(string(ctx.QueryArgs().Peek("format")))
	switch format {
	case "chat", "":
		h.executeChatMCPTool(ctx)
	case "responses":
		h.executeResponsesMCPTool(ctx)
	default:
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid format value, must be 'chat' or 'responses'")
		return
	}
}

// executeChatMCPTool handles POST /v1/mcp/tool/execute?format=chat - Execute MCP tool
func (h *MCPInferenceHandler) executeChatMCPTool(ctx *fasthttp.RequestCtx) {
	var req schemas.ChatAssistantMessageToolCall
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}

	// Validate required fields
	if req.Function.Name == nil || *req.Function.Name == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Tool function name is required")
		return
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel() // Ensure cleanup on function exit
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	// Execute MCP tool
	toolMessage, bifrostErr := h.client.ExecuteChatMCPTool(bifrostCtx, &req)
	if bifrostErr != nil {
		SendBifrostError(ctx, bifrostErr)
		return
	}

	// Send successful response
	SendJSON(ctx, toolMessage)
}

// executeResponsesMCPTool handles POST /v1/mcp/tool/execute?format=responses - Execute MCP tool
func (h *MCPInferenceHandler) executeResponsesMCPTool(ctx *fasthttp.RequestCtx) {
	var req schemas.ResponsesToolMessage
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}

	// Validate required fields
	if req.Name == nil || *req.Name == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Tool function name is required")
		return
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel() // Ensure cleanup on function exit
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	// Execute MCP tool
	toolMessage, bifrostErr := h.client.ExecuteResponsesMCPTool(bifrostCtx, &req)
	if bifrostErr != nil {
		SendBifrostError(ctx, bifrostErr)
		return
	}

	// Send successful response
	SendJSON(ctx, toolMessage)
}
