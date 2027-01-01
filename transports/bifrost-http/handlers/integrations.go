// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains integration management handlers for AI provider integrations.
package handlers

import (
	"context"
	"net/http"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/integrations"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
)

// IntegrationHandler manages HTTP requests for AI provider integrations
type IntegrationHandler struct {
	extensions            []integrations.ExtensionRouter
	liveVoiceRouter       *integrations.OpenAIVoiceRouter
	stopVoiceCatalog      context.CancelFunc
	wsResponses           *WSResponsesHandler
	wsCodexPassthrough    *WSCodexPassthroughHandler
	wsRealtime            *WSRealtimeHandler
	webrtcRealtime        *WebRTCRealtimeHandler
	realtimeClientSecrets *RealtimeClientSecretsHandler
}

// AccessResolver narrows the provider fan-out of a models listing to what the request may reach
type AccessResolver interface {
	NarrowListModelsProviders(bifrostCtx *schemas.BifrostContext)
}

// NewIntegrationHandler creates a new integration handler instance. client and handlerStore are
// required. WebSocket handlers may be nil if WebSocket support is not configured.
// accessResolver answers what a request may reach, the same way the inference handler's models
// manager does; nil leaves every listing with the fan-out it already had.
func NewIntegrationHandler(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, wsResponses *WSResponsesHandler, wsRealtime *WSRealtimeHandler, webrtcRealtime *WebRTCRealtimeHandler, realtimeClientSecrets *RealtimeClientSecretsHandler) (*IntegrationHandler, error) {
	if client == nil {
		return nil, MissingDependency("integration", "client")
	}
	if handlerStore == nil {
		return nil, MissingDependency("integration", "handlerStore")
	}
	// Initialize all available integration routers
	liveVoiceRouter := integrations.NewOpenAIVoiceRouter(client, handlerStore, accessResolver, logger)
	extensions := []integrations.ExtensionRouter{
		integrations.NewOpenAIRouter(client, handlerStore, accessResolver, logger),
		liveVoiceRouter,
		integrations.NewAnthropicRouter(client, handlerStore, accessResolver, logger),
		integrations.NewGenAIRouter(client, handlerStore, accessResolver, logger),
		integrations.NewLiteLLMRouter(client, handlerStore, accessResolver, logger),
		integrations.NewCohereRouter(client, handlerStore, accessResolver, logger),
		integrations.NewAzureRouter(client, handlerStore, accessResolver, logger),
		integrations.NewElevenlabsRouter(client, handlerStore, accessResolver, logger),
		integrations.NewLangChainRouter(client, handlerStore, accessResolver, logger),
		integrations.NewPydanticAIRouter(client, handlerStore, accessResolver, logger),
		integrations.NewBedrockRouter(client, handlerStore, accessResolver, logger),
		integrations.NewTypesafeRouter(client, handlerStore, accessResolver, logger),
		// passthrough routers
		integrations.NewGenAIPassthroughRouter(client, handlerStore, accessResolver, logger),
		integrations.NewChatGPTPassthroughRouter(client, handlerStore, accessResolver, logger),
		integrations.NewOpenAIPassthroughRouter(client, handlerStore, accessResolver, logger),
		integrations.NewAnthropicPassthroughRouter(client, handlerStore, accessResolver, logger),
		integrations.NewAzurePassthroughRouter(client, handlerStore, accessResolver, logger),
		integrations.NewBedrockPassthroughRouter(client, handlerStore, accessResolver, logger),
		integrations.NewSageMakerPassthroughRouter(client, handlerStore, accessResolver, logger),
		integrations.NewRunwarePassthroughRouter(client, handlerStore, accessResolver, logger),
		integrations.NewElevenlabsPassthroughRouter(client, handlerStore, accessResolver, logger),
		integrations.NewCursorRouter(client, handlerStore, accessResolver, logger),
	}

	// The Codex relay is a Responses WebSocket too, so it is served wherever that one is.
	var wsCodexPassthrough *WSCodexPassthroughHandler
	if wsResponses != nil {
		wsCodexPassthrough = newWSCodexPassthroughHandler(wsResponses.client, wsResponses.config, wsResponses.handlerStore)
	}

	return &IntegrationHandler{
		extensions:            extensions,
		liveVoiceRouter:       liveVoiceRouter,
		wsResponses:           wsResponses,
		wsCodexPassthrough:    wsCodexPassthrough,
		wsRealtime:            wsRealtime,
		webrtcRealtime:        webrtcRealtime,
		realtimeClientSecrets: realtimeClientSecrets,
	}, nil
}

// RegisterRoutes registers all integration routes for AI provider compatibility endpoints
func (h *IntegrationHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	// Register routes for each integration extension
	for _, extension := range h.extensions {
		extension.RegisterRoutes(r, middlewares...)
	}
	// Register WebSocket routes (base path + integration paths)
	if h.wsResponses != nil {
		h.wsResponses.RegisterRoutes(r, middlewares...)
	}
	if h.wsCodexPassthrough != nil {
		h.wsCodexPassthrough.RegisterRoutes(r, middlewares...)
	}
	if h.wsRealtime != nil {
		h.wsRealtime.RegisterRoutes(r, middlewares...)
	}
	if h.webrtcRealtime != nil {
		h.webrtcRealtime.RegisterRoutes(r, middlewares...)
	}
	if h.realtimeClientSecrets != nil {
		h.realtimeClientSecrets.RegisterRoutes(r, middlewares...)
	}
}

// StartLiveVoiceCatalog ties the public voice refresh worker to the integration
// handler's lifecycle, including server shutdown. 中文：复用现有集成处理器生命周期。
func (h *IntegrationHandler) StartLiveVoiceCatalog(ctx context.Context, client *http.Client, appDir string) {
	ctx, h.stopVoiceCatalog = context.WithCancel(ctx)
	h.liveVoiceRouter.StartVoiceCatalogSync(ctx, client, appDir)
}

func (h *IntegrationHandler) Close() {
	if h == nil {
		return
	}
	if h.stopVoiceCatalog != nil {
		h.stopVoiceCatalog()
	}
	if h.wsResponses != nil {
		h.wsResponses.Close()
	}
	if h.wsCodexPassthrough != nil {
		h.wsCodexPassthrough.Close()
	}
	if h.wsRealtime != nil {
		h.wsRealtime.Close()
	}
	if h.webrtcRealtime != nil {
		h.webrtcRealtime.Close()
	}
}

// SetLargePayloadHook sets the large payload detection hook on all integration routers
// that support it. This is used by enterprise to inject large payload optimization.
func (h *IntegrationHandler) SetLargePayloadHook(hook integrations.LargePayloadHook) {
	for _, extension := range h.extensions {
		if setter, ok := extension.(interface {
			SetLargePayloadHook(integrations.LargePayloadHook)
		}); ok {
			setter.SetLargePayloadHook(hook)
		}
	}
}

// SetLargeResponseHook sets the large response scanning hook on all integration routers
// that support it. Enterprise uses this to inject Phase B usage extraction into the
// response stream without embedding scanning logic in the OSS router.
func (h *IntegrationHandler) SetLargeResponseHook(hook integrations.LargeResponseHook) {
	for _, extension := range h.extensions {
		if setter, ok := extension.(interface {
			SetLargeResponseHook(integrations.LargeResponseHook)
		}); ok {
			setter.SetLargeResponseHook(hook)
		}
	}
}
