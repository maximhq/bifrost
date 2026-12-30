package handlers

import (
	"fmt"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// realtimeAuthRefusalMessage is what an anonymous realtime caller is told. It names the two
// credentials that work, because the realtime flow has a second one (the ephemeral client
// secret) that the generic inference message does not mention.
const realtimeAuthRefusalMessage = "authentication is required for realtime connections. Provide a virtual key (x-bf-vk or an sk-bf- bearer token), or an ephemeral client secret minted by POST /v1/realtime/client_secrets."

// refuseUnauthenticatedRealtime reports whether a realtime connection must be refused before it
// is established, and is the admission gate for every realtime transport (WebSocket upgrade and
// both WebRTC SDP routes).
//
// Realtime needs this gate because it is the one inference surface where accepting the
// connection already spends something: both transports select the operator's provider key and
// open an upstream session before any turn exists. The per-turn pipeline
// (RunRealtimeTurnPreHooks -> governance PreLLMHook) is the authoritative check for access and
// limits and keeps that job, but it first runs a turn too late to stop an anonymous client from
// standing up a session on the operator's key. Nothing in the transport middleware covers the
// gap either: inference auth is delegated wholesale to governance, whose refusal arrives with
// the first turn.
//
// The question asked here is deliberately the narrow one - "was any credential presented?" -
// answered by governance's own exported predicate rather than a second implementation of it, so
// admission cannot drift from the funnel's first step. It settles no limits, so it cannot
// double-count usage against the turns that follow.
//
// Any ephemeral client secret counts as a credential. Bifrost-minted tokens resolve through the
// shared mapping after admission. Unmapped tokens remain opaque provider credentials and are sent
// upstream so the provider remains authoritative about whether they are valid.
//
// Returns nil when the connection may proceed.
func refuseUnauthenticatedRealtime(
	enforceAuthOnInference bool,
	bifrostCtx *schemas.BifrostContext,
	authorizationHeader string,
) *schemas.BifrostError {
	// The operator has not asked for authentication on inference, so realtime is open for the
	// same reason every other inference route is. Closing it here regardless would make realtime
	// stricter than /v1/chat/completions on the same deployment.
	if !enforceAuthOnInference {
		return nil
	}
	if governance.PresentedAnyCredential(bifrostCtx) {
		return nil
	}
	if token := extractRealtimeBearerTokenFromHeader(authorizationHeader); isRealtimeEphemeralToken(token) {
		return nil
	}
	return newRealtimeWireBifrostError(401, "invalid_request_error", realtimeAuthRefusalMessage)
}

// realtimeUnresolvedCredentialMessage is what a caller presenting a credential governance could
// not resolve is told, mirroring the per-turn refusal so admission and turns name the same fault.
const realtimeUnresolvedCredentialMessage = "the provided credential does not exist, has expired, or has been revoked"

// refuseUnresolvedRealtimeCredential is the second admission question, asked after the
// per-request pipeline (RunPreRequestHooks) has resolved the request's access: the credential
// that was presented, did it turn out to exist? Without this, a forged sk-bf-* key passes the
// presence gate above, and the connection selects the operator's provider key and opens a real
// upstream session that only the first turn refuses - by which point it has already consumed a
// session slot and an upstream connection.
//
// It reads the answer governance recorded on the grant through governance's own exported
// predicate; nothing is resolved or re-implemented here, so admission cannot drift from what the
// per-turn pipeline enforces.
//
// token is the credential the transport extracted from whichever auth header carried it.
// Unmapped ephemeral client secrets (ek_*) are exempt: Bifrost may not have minted them, so
// absence of a local resolution proves nothing and the provider stays authoritative upstream.
// A mapped token whose mapping restored a virtual key is different: that key was placed on the
// context before the pipeline ran, so it is locally resolvable and must still resolve -
// otherwise a token minted before its virtual key was revoked would keep admitting connections
// for the remainder of its TTL. Callers therefore pass mappedVirtualKey only when the mapping
// carries a virtual key; a provider-token-only mapping (minted on an open deployment or with a
// direct provider key) restores nothing locally resolvable and keeps the exemption.
//
// Returns nil when the connection may proceed.
func refuseUnresolvedRealtimeCredential(
	enforceAuthOnInference bool,
	bifrostCtx *schemas.BifrostContext,
	token string,
	mappedVirtualKey bool,
) *schemas.BifrostError {
	if !enforceAuthOnInference {
		return nil
	}
	if isRealtimeEphemeralToken(token) && !mappedVirtualKey {
		return nil
	}
	if governance.PresentedCredentialResolved(bifrostCtx) {
		return nil
	}
	return newRealtimeWireBifrostError(401, "invalid_request_error", realtimeUnresolvedCredentialMessage)
}

// refuseUngrantedRealtimeModel is the third admission question, asked once the per-request
// pipeline has resolved the request's access and the target provider and model are known: may
// this access reach them? A key that exists but was not given the model would otherwise select the
// operator's provider key and open an upstream session (a WebSocket dial or an SDP exchange) that
// every turn then refuses.
//
// It reads governance's own answer (governance.RecordedAccessReaches, with config's live store and
// model catalog) and refuses with the status,
// type and wording governance refuses the turn with, so admission and turns cannot disagree. It
// settles no limits. Unlike the two questions above it does not follow EnforceAuthOnInference: a
// presented key that restricts models restricts them on an open deployment too, and a caller with
// no recorded access is never narrowed here.
//
// Returns nil when the connection may proceed.
func refuseUngrantedRealtimeModel(bifrostCtx *schemas.BifrostContext, config *lib.Config, provider schemas.ModelProvider, model string) *schemas.BifrostError {
	providerAllowed, modelAllowed := governance.RecordedAccessReaches(bifrostCtx, config.LiveStore, config.ModelCatalog, provider, model, schemas.RealtimeRequest)
	if !providerAllowed {
		return newRealtimeWireBifrostError(403, string(schemas.ErrorTypePolicyProviderBlocked), fmt.Sprintf("Provider '%s' is not allowed", provider))
	}
	if !modelAllowed {
		return newRealtimeWireBifrostError(403, string(schemas.ErrorTypePolicyModelBlocked), fmt.Sprintf("Model '%s' is not allowed", model))
	}
	return nil
}

// admitRealtimeRequest asks every admission question of a realtime request whose provider and model
// are known, in order, before any provider key is selected: a credential is presented when auth is
// enforced, a Bifrost-minted client secret is replaced by what it stands for, the per-request
// pipeline resolves the request's access, a presented credential resolved to something, and that
// access reaches the provider and model. Each realtime transport that knows its target before it
// selects a key calls this, so a check added here covers all of them.
//
// authorization is the Authorization the transport accepted (for a WebSocket, possibly from a
// subprotocol). It returns the bearer token and the client secret mapping it applied, for the key
// selection that follows.
func admitRealtimeRequest(
	client *bifrost.Bifrost,
	config *lib.Config,
	keys *livestore.Table[string, lib.RealtimeKeyMapping],
	bifrostCtx *schemas.BifrostContext,
	authorization string,
	provider schemas.ModelProvider,
	model string,
) (string, lib.RealtimeKeyMapping, bool, *schemas.BifrostError) {
	enforceAuthOnInference := config.ClientSettings().EnforceAuthOnInference
	if authErr := refuseUnauthenticatedRealtime(enforceAuthOnInference, bifrostCtx, authorization); authErr != nil {
		return "", lib.RealtimeKeyMapping{}, false, authErr
	}
	token := extractRealtimeBearerTokenFromHeader(authorization)
	mapping, mapped := lookupRealtimeEphemeralKeyMapping(keys, token)
	if mapped {
		applyRealtimeEphemeralKeyMapping(bifrostCtx, mapping)
	}
	client.RunPreRequestHooks(bifrostCtx, &schemas.BifrostRequest{
		RequestType:      schemas.RealtimeRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: provider, Model: model},
	})
	if authErr := refuseUnresolvedRealtimeCredential(enforceAuthOnInference, bifrostCtx, token, mapped && mapping.VirtualKey != ""); authErr != nil {
		return token, mapping, mapped, authErr
	}
	if modelErr := refuseUngrantedRealtimeModel(bifrostCtx, config, provider, model); modelErr != nil {
		return token, mapping, mapped, modelErr
	}
	return token, mapping, mapped, nil
}

// realtimeUpgradeHeaders captures a realtime WebSocket upgrade's headers, with the credential a
// browser carries in a subprotocol (or an Azure api-key) moved to Authorization when no
// Authorization was sent, so an explicit header keeps precedence.
func realtimeUpgradeHeaders(ctx *fasthttp.RequestCtx, path string) (*sessionHeaders, *schemas.BifrostError) {
	setupHeaders := captureSessionHeaders(ctx)
	if setupHeaders.authorization == "" {
		token, err := extractRealtimeSubprotocolAPIKey(ctx)
		if err != nil {
			return nil, newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error", err.Error())
		}
		if token != "" {
			setupHeaders.authorization = "Bearer " + token
		}
	}
	if setupHeaders.authorization == "" {
		if key := extractRealtimeAzureAPIKey(ctx, path); key != "" {
			setupHeaders.authorization = "Bearer " + key
		}
	}
	return setupHeaders, nil
}
