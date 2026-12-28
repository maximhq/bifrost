// Package governance provides utility functions for the governance plugin
package governance

import (
	"context"
	"fmt"
	"math"
	"strings"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/valyala/fasthttp"
)

// ParseVirtualKeyFromFastHTTPRequest parses the virtual key from FastHTTP request headers.
// Parameters:
//   - req: The FastHTTP request containing headers to parse
//
// Returns:
//   - *string: The virtual key if found, nil otherwise
func ParseVirtualKeyFromFastHTTPRequest(req *fasthttp.RequestCtx) *string {
	vkHeader := string(req.Request.Header.Peek("x-bf-vk"))
	if vkHeader != "" && strings.HasPrefix(strings.ToLower(vkHeader), VirtualKeyPrefix) {
		return bifrost.Ptr(vkHeader)
	}
	authHeader := string(req.Request.Header.Peek("Authorization"))
	if authHeader != "" {
		if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			authHeaderValue := strings.TrimSpace(authHeader[7:]) // Remove "Bearer " prefix
			if authHeaderValue != "" && strings.HasPrefix(strings.ToLower(authHeaderValue), VirtualKeyPrefix) {
				return bifrost.Ptr(authHeaderValue)
			}
		}
	}
	xAPIKey := string(req.Request.Header.Peek("x-api-key"))
	if xAPIKey != "" && strings.HasPrefix(strings.ToLower(xAPIKey), VirtualKeyPrefix) {
		return bifrost.Ptr(xAPIKey)
	}
	xGoogleAPIKey := string(req.Request.Header.Peek("x-goog-api-key"))
	if xGoogleAPIKey != "" && strings.HasPrefix(strings.ToLower(xGoogleAPIKey), VirtualKeyPrefix) {
		return bifrost.Ptr(xGoogleAPIKey)
	}
	azureAPIKey := string(req.Request.Header.Peek("api-key"))
	if azureAPIKey != "" && strings.HasPrefix(strings.ToLower(azureAPIKey), VirtualKeyPrefix) {
		return bifrost.Ptr(azureAPIKey)
	}
	// Azure AI Speech clients send their key as Ocp-Apim-Subscription-Key.
	speechAPIKey := string(req.Request.Header.Peek("Ocp-Apim-Subscription-Key"))
	if speechAPIKey != "" && strings.HasPrefix(strings.ToLower(speechAPIKey), VirtualKeyPrefix) {
		return bifrost.Ptr(speechAPIKey)
	}
	// ElevenLabs clients send their key as xi-api-key.
	elevenLabsAPIKey := string(req.Request.Header.Peek("xi-api-key"))
	if elevenLabsAPIKey != "" && strings.HasPrefix(strings.ToLower(elevenLabsAPIKey), VirtualKeyPrefix) {
		return bifrost.Ptr(elevenLabsAPIKey)
	}
	return nil
}

// IsModelRequiredForRequest checks if the requested model is required for this request
func IsModelRequiredForRequest(requestType schemas.RequestType) bool {
	// Here we will have to check for some requests which do not need model
	// For example, batches, container, files, videos, passthrough requests
	// For these requests, we will only check for provider filtering
	// Cached content list/retrieve/update/delete target a resource name (cachedContents/{id}),
	// not a model, so they carry no model to filter on; only create binds a cache to a model.
	// Responses retrieve/delete/cancel/input_items target a response_id, not a model.
	// Video edit's model is optional too — the OpenAI SDKs send none and the provider infers it from
	// the source video — so it is evaluated only when the caller supplies one, same as passthrough.
	if requestType == schemas.ListModelsRequest || requestType == schemas.MCPToolExecutionRequest || requestType == schemas.RelayRequest || requestType == schemas.BatchCreateRequest || requestType == schemas.BatchListRequest || requestType == schemas.BatchRetrieveRequest || requestType == schemas.BatchCancelRequest || requestType == schemas.BatchResultsRequest || requestType == schemas.FileUploadRequest || requestType == schemas.FileListRequest || requestType == schemas.FileRetrieveRequest || requestType == schemas.FileDeleteRequest || requestType == schemas.FileContentRequest || requestType == schemas.ContainerCreateRequest || requestType == schemas.ContainerListRequest || requestType == schemas.ContainerRetrieveRequest || requestType == schemas.ContainerDeleteRequest || requestType == schemas.ContainerFileCreateRequest || requestType == schemas.ContainerFileListRequest || requestType == schemas.ContainerFileRetrieveRequest || requestType == schemas.ContainerFileContentRequest || requestType == schemas.ContainerFileDeleteRequest || requestType == schemas.CachedContentListRequest || requestType == schemas.CachedContentRetrieveRequest || requestType == schemas.CachedContentUpdateRequest || requestType == schemas.CachedContentDeleteRequest || requestType == schemas.ResponsesRetrieveRequest || requestType == schemas.ResponsesRetrieveStreamRequest || requestType == schemas.ResponsesDeleteRequest || requestType == schemas.ResponsesCancelRequest || requestType == schemas.ResponsesInputItemsRequest || requestType == schemas.VideoRetrieveRequest || requestType == schemas.VideoDownloadRequest || requestType == schemas.VideoListRequest || requestType == schemas.VideoDeleteRequest || requestType == schemas.VideoRemixRequest || requestType == schemas.VideoEditRequest || requestType == schemas.PassthroughRequest || requestType == schemas.PassthroughStreamRequest || requestType == schemas.LiveContentRequest || requestType == schemas.LiveSidebandRequest {
		return false
	}
	return true
}

// batchModelBoundByProvider reports whether a provider's batch API runs the model named on the
// batch create request. Gemini (models/{m}:batchGenerateContent), Vertex (job model) and Bedrock
// (required modelId) do; OpenAI and Azure take only the uploaded input, whose rows each name their
// own model, so the request's model is at most a pricing hint there. A custom provider runs its
// base provider's batch API under its own name, so it is judged by the base type the configured
// providers record for it; a provider the store does not know is judged by its name.
func batchModelBoundByProvider(provider schemas.ModelProvider, configured InMemoryStore) bool {
	switch batchBaseProvider(provider, configured) {
	case schemas.OpenAI, schemas.Azure:
		return false
	default:
		return true
	}
}

// batchBaseProvider is the provider whose implementation runs provider's requests: the base type
// of a custom provider, otherwise provider itself.
func batchBaseProvider(provider schemas.ModelProvider, configured InMemoryStore) schemas.ModelProvider {
	return configuredBaseProvider(configured, provider)
}

// IsModelCheckedWhenPresent reports whether a request type whose model is optional
// should still be checked against the model allowlist when it does carry one.
//
// These are the types IsModelRequiredForRequest excludes because their model may
// legitimately be absent — a file-based batch names none, passthrough forwards raw
// routes, video edit lets the provider infer it. "Optional" must not mean
// "unenforced": when the caller does name a model, the allowlist applies.
func IsModelCheckedWhenPresent(requestType schemas.RequestType) bool {
	switch requestType {
	case schemas.PassthroughRequest, schemas.PassthroughStreamRequest,
		schemas.VideoEditRequest, schemas.BatchCreateRequest:
		return true
	default:
		return false
	}
}

// getWeight safely dereferences a *float64 weight pointer, returning 1.0 as default if nil.
// This allows distinguishing between "not set" (nil -> 1.0) and "explicitly set to 0" (0.0).
// A negative or non-finite weight counts as 0: the API rejects one, but config.json and older rows
// can still carry it, and summed into the draw it would select the first provider whatever the
// other weights say.
func getWeight(w *float64) float64 {
	if w == nil {
		return 1.0
	}
	if *w < 0 || math.IsNaN(*w) || math.IsInf(*w, 0) {
		return 0
	}
	return *w
}

// filterModelsForAccess drops the models a request may not use from a listing. The access decides,
// so a model reachable only through a permit composed onto the request is kept, and one the
// composition removed is dropped: the listing and the request agree by construction rather than by
// two implementations happening to match.
//
// The access is handed in rather than resolved here. A listing is produced after the request has
// been evaluated, and resolving again at that point would answer for whatever configuration has
// become since; what a caller may list is what it was admitted under. No access lists nothing: a
// request that presented nothing is not narrowed at all, and the caller gates on that before asking.
func (p *GovernancePlugin) filterModelsForAccess(access schemas.Access, models []schemas.Model) []schemas.Model {
	if access == nil {
		return []schemas.Model{}
	}

	filtered := make([]schemas.Model, 0, len(models))
	for _, model := range models {
		provider, modelName := schemas.ParseModelString(model.ID, "")
		if access.IsModelAllowed(string(provider), modelName) {
			filtered = append(filtered, model)
		}
	}
	return filtered
}

// filterPassthroughModelList trims a raw passthrough model list to the models access allows, using the filter the transport registered for the route.
func (p *GovernancePlugin) filterPassthroughModelList(ctx *schemas.BifrostContext, access schemas.Access, provider string, resp *schemas.BifrostPassthroughResponse) {
	filter, ok := ctx.Value(schemas.BifrostContextKeyPassthroughModelListFilter).(schemas.PassthroughModelListFilter)
	if !ok || filter == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}
	body, err := filter(resp.Body, func(model string) bool {
		return access != nil && access.IsModelAllowed(provider, model)
	})
	if err != nil {
		// Fail open: every turn is still checked against the allowlist.
		p.logger.Warn("governance: passthrough model list left unfiltered: %v", err)
		return
	}
	resp.Body = body
	// The upstream ETag names the unfiltered list.
	for _, headers := range []map[string]string{resp.Headers, resp.ExtraFields.ProviderResponseHeaders} {
		for k := range headers {
			if strings.EqualFold(k, "etag") {
				delete(headers, k)
			}
		}
	}
}

// validateRequiredHeaders checks that all configured required headers are present in the request.
// Headers are compared case-insensitively (both sides lowercased).
// Returns a BifrostError with status 400 if any required headers are missing, or nil if all present.
func (p *GovernancePlugin) validateRequiredHeaders(ctx *schemas.BifrostContext) *schemas.BifrostError {
	if p.requiredHeaders == nil || len(*p.requiredHeaders) == 0 {
		return nil
	}
	headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	if headers == nil {
		headers = map[string]string{}
	}
	var missing []string
	for _, h := range *p.requiredHeaders {
		if _, ok := headers[strings.ToLower(h)]; !ok {
			missing = append(missing, h)
		}
	}
	if len(missing) > 0 {
		return &schemas.BifrostError{
			Type:       bifrost.Ptr("missing_required_headers"),
			StatusCode: bifrost.Ptr(400),
			Error: &schemas.ErrorField{
				Message: fmt.Sprintf("missing required headers: %s", strings.Join(missing, ", ")),
			},
		}
	}
	return nil
}

// modelProviders types a list of provider names the way the routing layers read them.
func modelProviders(names []string) []schemas.ModelProvider {
	providers := make([]schemas.ModelProvider, 0, len(names))
	for _, name := range names {
		providers = append(providers, schemas.ModelProvider(name))
	}
	return providers
}

// hasDirectKeyAuth returns true when the transport accepted an admin-enabled direct provider key.
func hasDirectKeyAuth(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	_, ok := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key)
	return ok
}

// isCallerCredentialUsed reports whether the caller's own credential, not a configured key, is what
// this attempt sends to provider: a direct key, or a token that skips key selection on a provider core
// skips it for. The skip flag stays on the context across fallbacks, so the provider is checked the
// way core checks it; core drops a direct key before any fallback. A keyless custom provider is sent
// no key at all, a direct one included.
func isCallerCredentialUsed(ctx *schemas.BifrostContext, store InMemoryStore, provider schemas.ModelProvider, requestType schemas.RequestType) bool {
	if hasDirectKeyAuth(ctx) {
		if store == nil {
			return true
		}
		config, ok := configuredProvider(store, provider)
		return !ok || config.CustomProviderConfig == nil || !config.CustomProviderConfig.IsKeyLess
	}
	return bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipKeySelection) &&
		bifrost.IsKeySkippingAllowed(configuredBaseProvider(store, provider), requestType)
}

// presentedGrantBearingCredential reports whether the request carried a credential that should have
// produced a grant. Two do: a virtual key, and the identity a caller authenticated as. Each names an
// entity whose access is configured somewhere, so failing to find that entity is a failed
// authentication rather than an absent one.
//
// Both, not just the key, because a deployment may resolve grants from either. Reading only the key
// would refuse a caller who authenticated as themselves for not holding a key, and would let one whose
// configured access has gone missing proceed as though they had presented nothing, which is
// unrestricted.
//
// It asks what the request carried, never what that resolved to, and it asks the identity the
// transport settled: what was presented is that layer's to say. A context nothing settled an identity
// on, as one built outside a transport is, is read the way it always was.
//
// A direct key is not one of them, though it is a credential the request carried. It is a raw provider
// key supplied to bypass the configured key pool, so nothing in the governance model describes it and
// nothing could have resolved a grant for it. Counting it here would refuse every direct-key request for
// lacking an access it was never meant to have. It still answers the mandatory-auth question (something
// was presented), which is why that step asks about it separately.
func presentedGrantBearingCredential(ctx *schemas.BifrostContext) bool {
	// A context with no grant at all reads as nothing presented, the same answer an empty
	// identity gives. Worth stating explicitly because Grant() returns a nil interface rather
	// than a zero value, so reaching straight for Identity() panics: every request that reaches
	// Evaluate has a grant, but a transport asking this question directly (realtime admission)
	// can hold a context built before one was ever recorded.
	g := ctx.Grant()
	if g == nil {
		return false
	}
	if identity := g.Identity(); identity != nil {
		return identity.Presented() || identity.User() != nil
	}
	return false
}

// ungrantedUserAdmitted reports whether a signed-in user nothing grants access to is to be served
// anyway, as a key-less request is, rather than refused as access not found. Only a caller that
// asked for it and only for a user: Warp asks, because reaching its chat route already proves the
// user's role allows it, and on a deployment without access profiles no user ever holds a permit. A
// virtual key the request presents is never admitted this way - a key that resolves to nothing is a
// dead key whoever presents it - and neither is a request that names no user at all.
func ungrantedUserAdmitted(ctx *schemas.BifrostContext) bool {
	if !bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeyAdmitUngrantedUser) {
		return false
	}
	g := ctx.Grant()
	if g == nil {
		return false
	}
	identity := g.Identity()
	if identity == nil || identity.User() == nil {
		return false
	}
	return identity.Credential().Kind != string(grant.CredentialVirtualKey)
}

// pruneMCPIncludeToolsFromContext narrows a caller-provided include-tools list (stamped on ctx
// from the x-bf-mcp-include-tools header in lib/ctx.go) down to the tools the request's access
// allows, and writes the pruned list back to ctx. Returns true when a caller list was present,
// regardless of how many entries survived. The narrowing rule itself is the access's own, so every
// surface that honours the header narrows it identically.
func (p *GovernancePlugin) pruneMCPIncludeToolsFromContext(ctx *schemas.BifrostContext, access schemas.Access) bool {
	existing := ctx.Value(schemas.MCPContextKeyIncludeTools)
	if existing == nil {
		return false
	}
	requested, _ := existing.([]string)
	ctx.SetValue(schemas.MCPContextKeyIncludeTools, access.NarrowMCPToolIncludeList(requested))
	return true
}

// PresentedAnyCredential reports whether the request carried any credential at all that answers
// the mandatory-authentication question: a grant-bearing one (virtual key or authenticated
// identity), or a direct provider key. It is the exact question Evaluate's first step asks, and
// asking it alone costs nothing - it reads the context and settles no limits.
//
// Exported so a transport can admit or refuse a connection on the same answer, rather than
// reimplementing "was this authenticated" beside this one. Realtime is the caller that needs it:
// a WebSocket upgrade opens an upstream provider session on the operator's key before any turn
// exists to evaluate, so admission has to be decided at the upgrade, while the per-turn pipeline
// keeps owning access and limits. Callers must still let the per-request pipeline run - this
// answers only whether a credential was presented, never whether it grants what is being asked
// for, and it deliberately settles no limits so an admission check cannot double-count usage
// against the turns that follow.
func PresentedAnyCredential(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	return presentedGrantBearingCredential(ctx) || hasDirectKeyAuth(ctx)
}

// PresentedCredentialResolved reports whether the credential the request presented resolved to
// usable access. It is the second admission question realtime asks after PresentedAnyCredential:
// not "was something presented" but "did what was presented turn out to exist". It reads the
// answer ResolveAccess recorded on the request's grant rather than resolving anything itself, so
// callers must run the per-request pipeline (PreRequestHook) first; asked earlier it reports the
// credential unresolved, because it is.
//
// A direct provider key resolves to nothing by design (nothing in the governance model describes
// it), so it counts as resolved here: refusing it for lacking an access it was never meant to
// have would close direct-key requests entirely. A grant-bearing credential that resolved to no
// access, or to access whose permit is unusable (revoked, expired, inactive), is exactly the
// forged-or-revoked case this question exists to catch. Like PresentedAnyCredential, it settles
// no limits, so admission cannot double-count usage against the turns that follow.
func PresentedCredentialResolved(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	if hasDirectKeyAuth(ctx) {
		return true
	}
	if !presentedGrantBearingCredential(ctx) {
		return false
	}
	g := ctx.Grant()
	if g == nil {
		return false
	}
	access := g.Access()
	return access != nil && unusablePermit(access) == nil
}

// RecordedAccessReaches reports whether the access the per-request pipeline recorded lets the
// request reach provider, and model on it. It is the third admission question realtime asks, after
// PresentedAnyCredential and PresentedCredentialResolved: the credential exists, but was it given
// this provider and model? A realtime connection selects the operator's provider key and opens the
// upstream session before any turn exists, so without this a key denied the model still stands up
// that session, and only its turns are refused.
//
// It is the provider and model gate evaluateAccess applies per turn, skip flags included, read from
// the recorded access, so admission cannot drift from what the turns enforce. A request with no
// recorded access (a direct provider key, or no credential on an open deployment) is unrestricted,
// as it is there. Like the other admission questions it settles no limits, so callers run
// PreRequestHook first and admission cannot double-count usage against the turns that follow.
func RecordedAccessReaches(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string) (providerAllowed, modelAllowed bool) {
	if ctx == nil {
		return true, true
	}
	g := ctx.Grant()
	if g == nil {
		return true, true
	}
	access := g.Access()
	if access == nil {
		return true, true
	}
	skipProviderCheck := bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipProviderCheck)
	providerConfigured := access.IsProviderAllowed(string(provider))
	if !skipProviderCheck && !providerConfigured {
		return false, false
	}
	// As in evaluateAccess, a skipped provider gate the caller has no provider config for leaves
	// no model allowlist to check against.
	if bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipModelCheck) || (skipProviderCheck && !providerConfigured) {
		return true, true
	}
	return true, access.IsModelAllowed(string(provider), model)
}

// ResolvedVirtualKeyID returns the id of the virtual key the request resolved to, or "" when it
// presented none, presented one that matched no row, or matched a row whose access may not be used
// (inactive or expired). Like PresentedCredentialResolved it reads what the per-request pipeline
// recorded on the grant, so callers run PreRequestHook first, and it settles no limits.
//
// A transport that keys per-caller state on the virtual key uses this rather than the header or
// PresentedCredentialResolved: a direct key admits a request on its own, so the virtual key sent
// beside it is not checked by that answer, and a dead key's row names no caller entitled to a share.
func ResolvedVirtualKeyID(ctx *schemas.BifrostContext) string {
	if ctx == nil {
		return ""
	}
	g := ctx.Grant()
	if g == nil {
		return ""
	}
	identity := g.Identity()
	if identity == nil {
		return ""
	}
	vk := identity.VirtualKey()
	if vk == nil || vk.ID == "" {
		return ""
	}
	access := g.Access()
	if access == nil || unusablePermit(access) != nil {
		return ""
	}
	return vk.ID
}

// AppendAllProviderPermits completes a permit that grants every provider. Such a permit names none,
// so the providers it grants by the flag alone are materialised here, from what the deployment has
// configured, and the permit then carries its whole grant in one readable list.
//
// Doing it at permit construction rather than where a consumer reads the permit is what keeps every
// consumer honest: enumerating provider permits and asking whether the permit allows a provider give
// the same answer, so a listing cannot refuse what the request path admits. Built per request, so a
// provider added after the permit was last written is granted by the same rule.
//
// A provider the permit already names keeps its own entry: those are overrides, and the flag widens
// the set rather than relaxing them. A materialised entry narrows nothing - every model, every key,
// nothing blocked - and carries no weight, because a weight is a routing preference a provider
// config expresses and this one expresses none.
func AppendAllProviderPermits(permits []schemas.ProviderPermit, configured []string) []schemas.ProviderPermit {
	named := make(map[string]struct{}, len(permits))
	for i := range permits {
		named[permits[i].Provider] = struct{}{}
	}
	for _, provider := range configured {
		if provider == "" {
			continue
		}
		if _, dup := named[provider]; dup {
			continue
		}
		named[provider] = struct{}{}
		permits = append(permits, schemas.ProviderPermit{
			Provider:      provider,
			AllowedModels: schemas.WhiteList{"*"},
			KeyIDs:        schemas.WhiteList{"*"},
		})
	}
	return permits
}

// isLiveSessionContinuation reports a billing unit of an admitted live session: the continuation
// flag counts only on a live request, so no other path can skip request limits by setting it.
func isLiveSessionContinuation(ctx context.Context) bool {
	continuation, _ := ctx.Value(schemas.BifrostContextKeySessionContinuation).(bool)
	requestType, _ := ctx.Value(schemas.BifrostContextKeyHTTPRequestType).(schemas.RequestType)
	return continuation && requestType == schemas.LiveRequest
}
