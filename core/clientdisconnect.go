package bifrost

import (
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// completeOnClientDisconnect decides, per attempt, whether the upstream call should outlive the client.
// The default policy costs one context read; the datasheet is consulted only for complete_if_billed.
func completeOnClientDisconnect(ctx *schemas.BifrostContext, config *schemas.ProviderConfig, provider schemas.ModelProvider, model string, req *schemas.BifrostRequest) bool {
	if req == nil {
		return false
	}
	if override, ok := ctx.Value(schemas.BifrostContextKeyClientDisconnectOverride).(schemas.ClientDisconnectMode); ok && override != "" {
		return override == schemas.ClientDisconnectComplete
	}
	policy := config.OnClientDisconnect
	if policy.IsDefault() {
		return false
	}
	stream := IsStreamRequestType(req.RequestType)
	mode := policy.Unary
	if stream {
		mode = policy.Stream
	}
	if mode != schemas.ClientDisconnectCompleteIfBilled {
		return mode == schemas.ClientDisconnectComplete
	}
	caps := schemas.CapabilitiesFor(provider, model)
	return schemas.CompletesOnClientDisconnect(policy, caps, schemas.CancelBillingAPI(req.RequestType), stream, requestStoresResponse(ctx, req, provider, config.OpenAIConfig))
}

// requestStoresResponse reports whether the request asks the provider to keep its response.
// The Responses API stores by default; Chat Completions only when store is true.
func requestStoresResponse(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, provider schemas.ModelProvider, config *schemas.OpenAIConfig) bool {
	// Raw passthrough bypasses both the typed parameters and disable_store.
	var raw []byte
	switch {
	case req.ResponsesRequest != nil:
		raw = req.ResponsesRequest.RawRequestBody
	case req.ChatRequest != nil:
		raw = req.ChatRequest.RawRequestBody
	}
	if len(raw) > 0 && ctx.Value(schemas.BifrostContextKeyUseRawRequestBody) == true {
		store := providerUtils.GetJSONField(raw, "store")
		if !store.Exists() {
			return req.ResponsesRequest != nil
		}
		return store.Bool()
	}

	// The provider sets the context flag only during dispatch, after the
	// disconnect decision. Account for the converter override without mutating input.
	if config != nil && config.DisableStore {
		switch provider {
		case schemas.OpenAI, schemas.Bedrock, schemas.BedrockMantle:
			return false
		case schemas.Fireworks, schemas.Vertex:
			if req.ResponsesRequest != nil {
				return false
			}
		}
	}
	switch {
	case req.ResponsesRequest != nil:
		params := req.ResponsesRequest.Params
		return params == nil || params.Store == nil || *params.Store
	case req.ChatRequest != nil:
		params := req.ChatRequest.Params
		return params != nil && params.Store != nil && *params.Store
	}
	return false
}

// clientDisconnected reports whether the transport kept this call running after the client left.
func clientDisconnected(ctx *schemas.BifrostContext) bool {
	gone, _ := ctx.Value(schemas.BifrostContextKeyClientDisconnected).(bool)
	return gone
}

// checkClientDisconnect closes the gap between watcher ticks before another
// upstream attempt. A positive result also belongs on the terminal log row.
func checkClientDisconnect(ctx *schemas.BifrostContext) bool {
	if clientDisconnected(ctx) {
		return true
	}
	if !ctx.ProbeClientDisconnect() {
		return false
	}
	ctx.SetValue(schemas.BifrostContextKeyClientDisconnected, true)
	return true
}

// unbilledStreamCancellation suppresses only local estimates. Provider usage
// remains authoritative, and timeouts keep the ordinary estimation path.
func unbilledStreamCancellation(ctx *schemas.BifrostContext, config *schemas.ProviderConfig, provider schemas.ModelProvider, model string, req *schemas.BifrostRequest, failure *schemas.BifrostError) bool {
	if failure.Error == nil || failure.Error.Type == nil || *failure.Error.Type != schemas.RequestCancelled {
		return false
	}
	caps := schemas.CapabilitiesFor(provider, model)
	return caps.CancelBillingFor(schemas.CancelBillingAPI(failure.ExtraFields.RequestType), true, requestStoresResponse(ctx, req, provider, config.OpenAIConfig)) == schemas.CancelBillingNone
}
