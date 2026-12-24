package bifrost

import (
	"fmt"
	"net/http"

	"github.com/maximhq/bifrost/core/schemas"
)

// passthroughRouteAllowed reports whether a provider's passthrough policy forwards req. The
// ChatGPT Codex, Google Cloud Code and OpenCode surfaces on the caller's own credential are not governed by
// the policy (their routers fix the host and route list). A virtual key can send neither an unrooted path, which the rule
// matcher would read as a listed one, nor a method override, which would widen a method-limited
// rule, nor a host it named itself.
func passthroughRouteAllowed(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, policy *schemas.PassthroughPolicy, req *schemas.BifrostPassthroughRequest) bool {
	if policy == nil || passthroughCallerCredentialTrusted(ctx, baseProvider, req) {
		return true
	}
	if callerHoldsVirtualKey(ctx) && passthroughVirtualKeyForbidden(ctx, req) != "" {
		return false
	}
	for i := range policy.AllowedRoutes {
		if policy.AllowedRoutes[i].Matches(req.Method, req.APIVersion, req.Path) {
			return true
		}
	}
	return false
}

// passthroughGateError is the passthrough admission the worker runs before key selection, for
// providerKey with config and its resolved base type: the provider's policy when it has one, else
// the virtual-key default. Nil means the request may proceed.
func passthroughGateError(ctx *schemas.BifrostContext, providerKey schemas.ModelProvider, config *schemas.ProviderConfig, baseProvider schemas.ModelProvider, requestType schemas.RequestType, req *schemas.BifrostPassthroughRequest) *schemas.BifrostError {
	// Each refusal is declared in its own branch, so an admitted request allocates nothing: a
	// refusal declared before the checks would escape to the heap on every call.
	if config.Passthrough != nil {
		if passthroughRouteAllowed(ctx, baseProvider, config.Passthrough, req) {
			return nil
		}
		refusal := newPassthroughRouteNotAllowedError(ctx, providerKey, requestType, req)
		return &refusal
	}
	if !passthroughDefaultRefuses(ctx, config.CustomProviderConfig, baseProvider, config.NetworkConfig.BaseURL, req) {
		return nil
	}
	refusal := newPassthroughDefaultRouteNotAllowedError(ctx, providerKey, requestType, req)
	return &refusal
}

// CheckPassthroughRoute runs the worker's passthrough admission for req on providerKey, for a
// transport that opens an upstream connection itself before any request reaches the worker (the
// Codex WebSocket handshake). Nil means admitted; an unknown provider is refused.
func (bifrost *Bifrost) CheckPassthroughRoute(ctx *schemas.BifrostContext, providerKey schemas.ModelProvider, req *schemas.BifrostPassthroughRequest) *schemas.BifrostError {
	config, err := bifrost.account.GetConfigForProvider(providerKey)
	if err != nil || config == nil {
		refusal := newPassthroughRouteNotAllowedError(ctx, providerKey, schemas.PassthroughStreamRequest, req)
		return &refusal
	}
	return passthroughGateError(ctx, providerKey, config, bifrost.baseProviderType(providerKey), schemas.PassthroughStreamRequest, req)
}

// newPassthroughRouteNotAllowedError names the route as the client called it and what to change,
// so the operator can copy an unlisted route into the provider's allowed routes.
func newPassthroughRouteNotAllowedError(ctx *schemas.BifrostContext, provider schemas.ModelProvider, requestType schemas.RequestType, req *schemas.BifrostPassthroughRequest) schemas.BifrostError {
	return newPassthroughRouteRefusal(ctx, provider, requestType, req, "passthrough route %s %s is not allowed for provider %s; add it to the provider's passthrough allowed routes")
}

// newPassthroughRouteRefusal builds the 403 passthrough_route_not_allowed error once, formatting
// routeMessage with the method, the route as the client called it and the provider. A virtual-key
// request refused for what it carries rather than its route says what to remove instead, since
// listing the route would not help.
func newPassthroughRouteRefusal(ctx *schemas.BifrostContext, provider schemas.ModelProvider, requestType schemas.RequestType, req *schemas.BifrostPassthroughRequest, routeMessage string) schemas.BifrostError {
	message := routeMessage
	if callerHoldsVirtualKey(ctx) {
		if remove := passthroughVirtualKeyForbidden(ctx, req); remove != "" {
			message = "passthrough route %s %s is not allowed for provider %s: " + remove
		}
	}
	routePath := req.Path
	if req.APIVersion != "" {
		routePath = "/" + req.APIVersion + req.Path
	}
	return schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     new(http.StatusForbidden),
		Error: &schemas.ErrorField{
			Message: fmt.Sprintf(message, req.Method, routePath, provider),
			Code:    new("passthrough_route_not_allowed"),
		},
		ExtraFields: schemas.BifrostErrorExtraFields{
			Provider:               provider,
			RequestType:            requestType,
			OriginalModelRequested: req.Model,
			ResolvedModelUsed:      req.Model,
		},
	}
}
