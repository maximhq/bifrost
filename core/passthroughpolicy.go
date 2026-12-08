package bifrost

import (
	"fmt"
	"net/http"

	"github.com/maximhq/bifrost/core/schemas"
)

// passthroughRouteAllowed reports whether a provider's passthrough policy forwards req. The
// ChatGPT Codex surface sent on the caller's own credential is not governed by the policy (its
// router fixes the host and route list); any other host-backed request is, since a host override
// on the public request trusts nothing by itself.
func passthroughRouteAllowed(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, policy *schemas.PassthroughPolicy, req *schemas.BifrostPassthroughRequest) bool {
	if policy == nil || (req.UpstreamURL != "" && passthroughUsesCallerCredential(ctx, baseProvider, req)) {
		return true
	}
	for i := range policy.AllowedRoutes {
		if policy.AllowedRoutes[i].Matches(req.Method, req.APIVersion, req.Path) {
			return true
		}
	}
	return false
}

// newPassthroughRouteNotAllowedError names the route as the client called it, so the
// operator can copy it into the provider's allowed routes.
func newPassthroughRouteNotAllowedError(provider schemas.ModelProvider, requestType schemas.RequestType, req *schemas.BifrostPassthroughRequest) schemas.BifrostError {
	return newPassthroughRouteRefusal(provider, requestType, req, "passthrough route %s %s is not allowed for provider %s; add it to the provider's passthrough allowed routes")
}

// newPassthroughRouteRefusal builds the 403 passthrough_route_not_allowed error once, formatting
// message with the method, the route as the client called it and the provider.
func newPassthroughRouteRefusal(provider schemas.ModelProvider, requestType schemas.RequestType, req *schemas.BifrostPassthroughRequest, message string) schemas.BifrostError {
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
