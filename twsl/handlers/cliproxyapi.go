// Package handlers holds the twsl edition's HTTP endpoints.
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	cliproxyapi "github.com/twsl/bifrost/twsl/plugins/cliproxyapi"
	"github.com/valyala/fasthttp"
)

// CliproxyAPIManager is the adapter the edition endpoints delegate to. The
// compiled-in cliproxyapi plugin implements it.
type CliproxyAPIManager interface {
	Credentials(ctx context.Context) (cliproxyapi.CredentialsResponse, error)
	CredentialModels(ctx context.Context, id string) (cliproxyapi.ModelsResponse, error)
	APICall(ctx context.Context, req cliproxyapi.APICallRequest) (cliproxyapi.APICallResponse, error)
	ResetCooldown(ctx context.Context, authIndex string) (cliproxyapi.ResetResponse, error)
}

// CliproxyAPIHandler serves the CLIProxyAPI-compatible management paths.
type CliproxyAPIHandler struct {
	manager CliproxyAPIManager
}

// NewCliproxyAPIHandler creates the handler. manager is required.
func NewCliproxyAPIHandler(manager CliproxyAPIManager) (*CliproxyAPIHandler, error) {
	if manager == nil {
		return nil, handlers.MissingDependency("cliproxyapi", "manager")
	}
	return &CliproxyAPIHandler{manager: manager}, nil
}

// RegisterRoutes registers both wire formats on the edition's router. The
// management middleware chain passed by BootstrapWith supplies session/Bearer
// auth and the other configured middlewares. A path already owned by the
// transport is left alone: an edition cannot shadow a built-in route.
func (h *CliproxyAPIHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	if r == nil {
		return
	}
	registered := make(map[string]map[string]struct{})
	for method, paths := range r.List() {
		registered[method] = make(map[string]struct{}, len(paths))
		for _, path := range paths {
			registered[method][path] = struct{}{}
		}
	}
	for _, route := range cliproxyapi.Routes {
		handler := handlerForRoute(h, route.Name)
		if handler == nil {
			continue
		}
		if _, exists := registered[route.Method][route.Path]; exists {
			continue
		}
		r.Handle(route.Method, route.Path, lib.ChainMiddlewares(handler, middlewares...))
		if registered[route.Method] == nil {
			registered[route.Method] = make(map[string]struct{})
		}
		registered[route.Method][route.Path] = struct{}{}
	}
}

func handlerForRoute(h *CliproxyAPIHandler, name string) fasthttp.RequestHandler {
	switch name {
	case cliproxyapi.RouteGroup + ".credentials", cliproxyapi.RouteGroup + ".authFiles":
		return h.credentials
	case cliproxyapi.RouteGroup + ".credentialModels", cliproxyapi.RouteGroup + ".authFileModels":
		return h.credentialModels
	case cliproxyapi.RouteGroup + ".apiCall", cliproxyapi.RouteGroup + ".legacyAPICall":
		return h.apiCall
	case cliproxyapi.RouteGroup + ".cooldownReset", cliproxyapi.RouteGroup + ".resetQuota":
		return h.cooldownReset
	default:
		return nil
	}
}

func (h *CliproxyAPIHandler) credentials(ctx *fasthttp.RequestCtx) {
	noStore(ctx)
	result, err := h.manager.Credentials(ctx)
	if err != nil {
		sendAdapterError(ctx, "list credentials", err)
		return
	}
	handlers.SendJSON(ctx, result)
}

func (h *CliproxyAPIHandler) credentialModels(ctx *fasthttp.RequestCtx) {
	noStore(ctx)
	name := string(ctx.QueryArgs().Peek("name"))
	if name == "" {
		handlers.SendError(ctx, fasthttp.StatusBadRequest, "name is required")
		return
	}
	result, err := h.manager.CredentialModels(ctx, name)
	if err != nil {
		sendAdapterError(ctx, "list credential models", err)
		return
	}
	handlers.SendJSON(ctx, result)
}

func (h *CliproxyAPIHandler) apiCall(ctx *fasthttp.RequestCtx) {
	noStore(ctx)
	var req cliproxyapi.APICallRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		handlers.SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	result, err := h.manager.APICall(ctx, req)
	if err != nil {
		sendAdapterError(ctx, "upstream call", err)
		return
	}
	handlers.SendJSON(ctx, result)
}

func (h *CliproxyAPIHandler) cooldownReset(ctx *fasthttp.RequestCtx) {
	noStore(ctx)
	var req struct {
		AuthIndex string `json:"auth_index"`
	}
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		handlers.SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	if strings.TrimSpace(req.AuthIndex) == "" {
		handlers.SendError(ctx, fasthttp.StatusBadRequest, "auth_index is required")
		return
	}
	_, err := h.manager.ResetCooldown(ctx, req.AuthIndex)
	if err == nil {
		handlers.SendJSON(ctx, cliproxyapi.ResetResponse{Status: "ok", AuthIndex: req.AuthIndex})
		return
	}
	sendAdapterError(ctx, "reset cooldown", err)
}

func noStore(ctx *fasthttp.RequestCtx) {
	ctx.Response.Header.Set("Cache-Control", "no-store")
}

func sendAdapterError(ctx *fasthttp.RequestCtx, operation string, err error) {
	switch {
	case errors.Is(err, cliproxyapi.ErrNotFound):
		handlers.SendError(ctx, fasthttp.StatusNotFound, err.Error())
	case errors.Is(err, cliproxyapi.ErrInvalidRequest), errors.Is(err, cliproxyapi.ErrUnsupportedURL):
		handlers.SendError(ctx, fasthttp.StatusBadRequest, err.Error())
	case errors.Is(err, cliproxyapi.ErrUnsupportedReset):
		handlers.SendError(ctx, fasthttp.StatusNotImplemented, err.Error())
	default:
		handlers.SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("%s failed: %v", operation, err))
	}
}
