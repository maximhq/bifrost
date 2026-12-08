package bifrost

import (
	"cmp"
	"net/http"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// passthroughDefaultRoute is one inference route a virtual-key caller may reach on a built-in
// provider that has no passthrough policy. pattern is a rooted path matched one segment at a
// time: "*" matches any single segment, "*<suffix>" matches a segment that ends in suffix after
// at least one other byte (Gemini's "*:generateContent"), and every other segment matches only
// itself. Wildcards never match an empty, "." or ".." segment.
type passthroughDefaultRoute struct {
	method  string
	pattern string
}

// passthroughRoutes builds the routes that allow method on each of patterns.
func passthroughRoutes(method string, patterns ...string) []passthroughDefaultRoute {
	routes := make([]passthroughDefaultRoute, len(patterns))
	for i, pattern := range patterns {
		routes[i] = passthroughDefaultRoute{method, pattern}
	}
	return routes
}

// joinPassthroughRoutes concatenates route groups, prefixing every pattern with prefix.
func joinPassthroughRoutes(prefix string, groups ...[]passthroughDefaultRoute) []passthroughDefaultRoute {
	var routes []passthroughDefaultRoute
	for _, group := range groups {
		for _, route := range group {
			routes = append(routes, passthroughDefaultRoute{route.method, prefix + route.pattern})
		}
	}
	return routes
}

// The per-provider tables are built once when the package loads and are read-only afterwards.
// Continuations of a run (Responses reads, cancels and deletes, Interactions reads, cancels and
// deletes, video reads, edits, extensions and remixes, and Veo operation polls) count as inference, and so do token
// counting and model catalog reads. Everything else is management (files, uploads, fine-tuning, batches, vector
// stores, assistants, threads, containers, evals, organization routes, stored chat completions,
// the video list and video deletion, cached contents, tuned models, corpora, top-level
// operations, datasets, voices, history, dubbing and the like).
var (
	// openAIResponsesAndVideoOps are the OpenAI Responses and video routes, relative to the API root.
	openAIResponsesAndVideoOps = joinPassthroughRoutes("",
		passthroughRoutes(http.MethodPost, "/responses", "/responses/compact", "/responses/input_tokens", "/responses/*/cancel", "/videos", "/videos/edits", "/videos/extensions", "/videos/*/remix"),
		passthroughRoutes(http.MethodGet, "/responses/*", "/responses/*/input_items", "/videos/*", "/videos/*/content"),
		passthroughRoutes(http.MethodDelete, "/responses/*"),
	)
	// openAIDefaultRoutes is relative to the API root: the provider adds "/v1" back.
	openAIDefaultRoutes = joinPassthroughRoutes("", openAIResponsesAndVideoOps,
		passthroughRoutes(http.MethodPost, "/chat/completions", "/completions", "/embeddings", "/audio/speech",
			"/audio/transcriptions", "/audio/translations", "/images/generations", "/images/edits", "/moderations", "/images/variations"),
		passthroughRoutes(http.MethodGet, "/models", "/models/*"),
	)
	anthropicDefaultRoutes = joinPassthroughRoutes("/v1",
		passthroughRoutes(http.MethodPost, "/messages", "/messages/count_tokens", "/complete"),
		passthroughRoutes(http.MethodGet, "/models", "/models/*"),
	)
	// interactionOps are the documented Interactions operations: create, get, delete and the
	// slash-form cancel (https://ai.google.dev/api/interactions-api, v1 and v1beta). There is no
	// list, and a resume is a new create that names previous_interaction_id.
	interactionOps = joinPassthroughRoutes("",
		passthroughRoutes(http.MethodPost, "/interactions", "/interactions/*/cancel"),
		passthroughRoutes(http.MethodGet, "/interactions/*"),
		passthroughRoutes(http.MethodDelete, "/interactions/*"),
	)
	// geminiDefaultRoutes are documented on v1 and v1beta; geminiBetaRoutes on v1beta only.
	geminiDefaultRoutes = joinPassthroughRoutes("", interactionOps,
		passthroughRoutes(http.MethodPost, "/models/*:generateContent", "/models/*:streamGenerateContent", "/models/*:countTokens",
			"/models/*:embedContent", "/models/*:batchEmbedContents"),
		passthroughRoutes(http.MethodGet, "/models", "/models/*"),
	)
	geminiBetaRoutes = joinPassthroughRoutes("",
		passthroughRoutes(http.MethodPost, "/models/*:predict", "/models/*:predictLongRunning"),
		passthroughRoutes(http.MethodGet, "/models/*/operations/*"),
	)
	// vertexDefaultRoutes is relative to the optional /projects/{p}/locations/{l} prefix. Vertex
	// serves Interactions on v1beta1 only (v1 answers 404), so those are matched separately.
	// A deployed endpoint (a tuned model) takes only its inference operations, never management ones.
	vertexDefaultRoutes = joinPassthroughRoutes("",
		joinPassthroughRoutes("/publishers/*/models", passthroughRoutes(http.MethodPost, "/*:generateContent",
			"/*:streamGenerateContent", "/*:countTokens", "/*:predict", "/*:predictLongRunning", "/*:fetchPredictOperation", "/*:rawPredict", "/*:streamRawPredict", "/*:embedContent", "/*:batchEmbedContents")),
		joinPassthroughRoutes("/endpoints", passthroughRoutes(http.MethodPost, "/*:generateContent", "/*:streamGenerateContent", "/*:countTokens", "/*:predict", "/*:rawPredict", "/*:streamRawPredict")),
		passthroughRoutes(http.MethodPost, "/endpoints/openapi/chat/completions"),
	)
	// chatGPTCodexRoutes are the two operations of the ChatGPT Codex surface.
	chatGPTCodexRoutes = joinPassthroughRoutes("", passthroughRoutes(http.MethodPost, schemas.ChatGPTCodexResponsesPath),
		passthroughRoutes(http.MethodGet, schemas.ChatGPTCodexModelsPath))
)

// passthroughMethodOverrideHeaders are the headers some APIs (Google's among them) read to run a
// call as another method than the one it was sent with; the relay drops the same set.
var passthroughMethodOverrideHeaders = [...]string{"x-http-method-override", "x-http-method", "x-method-override"}

// passthroughDefaultRefuses reports whether the inference-only default refuses req. It applies
// when the caller holds a virtual key (read from the settled grant, never from a header) on a
// built-in provider (a custom provider opts in with its own policy), and runs only when the
// provider has no passthrough policy. It refuses an unrooted path and a method override, so the
// upstream runs the operation that was checked; leaves a request sent on the caller's own
// credential alone, since no operator key is used; and otherwise refuses every route that is not
// an inference route of the provider's base type at baseURL. Time O(R*S + H + U) for the R routes
// of the base type, S path segments, H forwarded headers and U bytes of baseURL; no allocation.
func passthroughDefaultRefuses(ctx *schemas.BifrostContext, custom *schemas.CustomProviderConfig, baseProvider schemas.ModelProvider, baseURL string, req *schemas.BifrostPassthroughRequest) bool {
	if custom != nil || !callerHoldsVirtualKey(ctx) {
		return false
	}
	if (req.Path != "" && req.Path[0] != '/') || passthroughCarriesMethodOverride(ctx, req) {
		return true
	}
	if passthroughUsesCallerCredential(ctx, baseProvider, req) {
		return false
	}
	return !passthroughInferenceRouteAllowed(baseProvider, baseURL, req)
}

// passthroughCarriesMethodOverride reports whether req reaches the upstream with a method override,
// in its own headers or in the request-context headers providers forward with them.
func passthroughCarriesMethodOverride(ctx *schemas.BifrostContext, req *schemas.BifrostPassthroughRequest) bool {
	for name := range req.SafeHeaders {
		if isPassthroughMethodOverride(name) {
			return true
		}
	}
	extra, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	for name := range extra {
		if isPassthroughMethodOverride(name) {
			return true
		}
	}
	return false
}

// isPassthroughMethodOverride reports whether name, in any letter case, is a method override header.
func isPassthroughMethodOverride(name string) bool {
	for _, header := range passthroughMethodOverrideHeaders {
		if strings.EqualFold(name, header) {
			return true
		}
	}
	return false
}

// passthroughUsesCallerCredential reports whether the transport sends req on the caller's own
// credential: it skipped key selection (a reserved context key plugins cannot write) and the base
// provider honors the skip for passthrough, so no operator key is chosen. A host-backed request
// qualifies only as the ChatGPT Codex surface (OpenAI, the ChatGPT host, a Codex operation): a
// host override on the public request trusts nothing by itself.
func passthroughUsesCallerCredential(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, req *schemas.BifrostPassthroughRequest) bool {
	if ctx == nil {
		return false
	}
	if skip, _ := ctx.Value(schemas.BifrostContextKeySkipKeySelection).(bool); !skip || !isKeySkippingAllowed(baseProvider, schemas.PassthroughRequest) {
		return false
	}
	if baseProvider == schemas.OpenAI || req.UpstreamURL != "" {
		return baseProvider == schemas.OpenAI && req.UpstreamURL == schemas.ChatGPTUpstreamURL &&
			matchPassthroughDefaultRoutes(chatGPTCodexRoutes, req.Method, req.Path)
	}
	return true
}

// callerHoldsVirtualKey reports whether the request's settled grant names a virtual key.
func callerHoldsVirtualKey(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	grant := ctx.Grant()
	if grant == nil {
		return false
	}
	identity := grant.Identity()
	return identity != nil && identity.VirtualKey() != nil
}

// passthroughInferenceRouteAllowed reports whether req is an inference route of provider at baseURL.
// Bedrock and SageMaker forward only runtime operations; Azure, ElevenLabs and Runware have no table
// yet and stay as they were. A provider outside the table forwards nothing.
func passthroughInferenceRouteAllowed(provider schemas.ModelProvider, baseURL string, req *schemas.BifrostPassthroughRequest) bool {
	switch provider {
	case schemas.Bedrock, schemas.SageMaker, schemas.Azure, schemas.Elevenlabs, schemas.Runware:
		return true
	case schemas.OpenAI:
		return req.APIVersion == "" && matchPassthroughDefaultRoutes(openAIDefaultRoutes, req.Method, trimPassthroughVersionSegment(req.Path))
	case schemas.Anthropic:
		return req.APIVersion == "" && matchPassthroughDefaultRoutes(anthropicDefaultRoutes, req.Method, req.Path)
	case schemas.Gemini:
		switch geminiPassthroughVersion(baseURL, req.APIVersion) {
		case "", "v1beta":
			return matchPassthroughDefaultRoutes(geminiDefaultRoutes, req.Method, req.Path) ||
				matchPassthroughDefaultRoutes(geminiBetaRoutes, req.Method, req.Path)
		case "v1":
			return matchPassthroughDefaultRoutes(geminiDefaultRoutes, req.Method, req.Path)
		}
		return false
	case schemas.Vertex:
		return vertexInferenceRouteAllowed(req)
	}
	return false
}

// geminiPassthroughVersion returns the API version a Gemini passthrough request is sent to: the
// provider sends to its base URL (v1beta when unset) plus the path, so the base URL's last segment
// decides when it is a version ("v" then a digit), else the caller's version. O(U), no allocation.
func geminiPassthroughVersion(baseURL, callerVersion string) string {
	base := strings.TrimRight(cmp.Or(baseURL, "https://generativelanguage.googleapis.com/v1beta"), "/")
	i := strings.LastIndexByte(base, '/')
	if segment := base[i+1:]; i > strings.Index(base, "://")+2 && len(segment) > 1 && segment[0] == 'v' && segment[1] >= '0' && segment[1] <= '9' {
		return segment
	}
	return callerVersion
}

// vertexInferenceRouteAllowed matches a Vertex route the way the provider builds it: leading
// "/v1" segments are dropped, and the /projects/{p}/locations/{l} prefix is optional because the
// provider fills in the key's project and region. Vertex documents v1 and v1beta1, and an omitted
// version is v1.
func vertexInferenceRouteAllowed(req *schemas.BifrostPassthroughRequest) bool {
	switch req.APIVersion {
	case "", "v1", "v1beta1":
	default:
		return false
	}
	p := req.Path
	for p == "/v1" || strings.HasPrefix(p, "/v1/") {
		p = p[len("/v1"):]
	}
	if rest, ok := cutPassthroughProjectLocation(p); ok {
		p = rest
	}
	return matchPassthroughDefaultRoutes(vertexDefaultRoutes, req.Method, p) ||
		(req.APIVersion == "v1beta1" && matchPassthroughDefaultRoutes(interactionOps, req.Method, p))
}

// cutPassthroughProjectLocation strips a leading /projects/{p}/locations/{l} from p.
func cutPassthroughProjectLocation(p string) (string, bool) {
	for _, literal := range [...]string{"projects", "", "locations", ""} {
		if p == "" {
			return "", false
		}
		segment, rest := cutPassthroughDefaultSegment(p[1:])
		if literal == "" {
			if !matchPassthroughDefaultSegment("*", segment) {
				return "", false
			}
		} else if segment != literal {
			return "", false
		}
		p = rest
	}
	return p, true
}

// trimPassthroughVersionSegment drops a leading "/v1" segment, which the OpenAI provider adds
// back, so "/chat/completions" and "/v1/chat/completions" name the same route.
func trimPassthroughVersionSegment(p string) string {
	if p == "/v1" || strings.HasPrefix(p, "/v1/") {
		return p[len("/v1"):]
	}
	return p
}

// matchPassthroughDefaultRoutes reports whether any route allows method and p.
func matchPassthroughDefaultRoutes(routes []passthroughDefaultRoute, method, p string) bool {
	for i := range routes {
		if routes[i].method == method && matchPassthroughDefaultPath(routes[i].pattern, p) {
			return true
		}
	}
	return false
}

// matchPassthroughDefaultPath walks pattern and p one segment at a time without allocating.
// Both must have the same number of segments.
func matchPassthroughDefaultPath(pattern, p string) bool {
	for {
		if pattern == "" || p == "" {
			return pattern == p
		}
		patternSegment, patternRest := cutPassthroughDefaultSegment(pattern[1:])
		pathSegment, pathRest := cutPassthroughDefaultSegment(p[1:])
		if !matchPassthroughDefaultSegment(patternSegment, pathSegment) {
			return false
		}
		pattern, p = patternRest, pathRest
	}
}

// matchPassthroughDefaultSegment matches one path segment against one pattern segment.
func matchPassthroughDefaultSegment(pattern, segment string) bool {
	if pattern == "" || pattern[0] != '*' {
		return pattern == segment
	}
	if segment == "" || segment == "." || segment == ".." {
		return false
	}
	suffix := pattern[1:]
	return len(segment) > len(suffix) && strings.HasSuffix(segment, suffix)
}

// newPassthroughDefaultRouteNotAllowedError names the refused route and how to allow it.
func newPassthroughDefaultRouteNotAllowedError(provider schemas.ModelProvider, requestType schemas.RequestType, req *schemas.BifrostPassthroughRequest) schemas.BifrostError {
	return newPassthroughRouteRefusal(provider, requestType, req, "passthrough route %s %s is not allowed for virtual keys on provider %s: a provider without a passthrough policy forwards only inference routes to virtual keys; to allow this route, add it to the provider's passthrough allowed routes")
}

// cutPassthroughDefaultSegment splits s at its first "/", keeping the "/" on the remainder.
func cutPassthroughDefaultSegment(s string) (string, string) {
	if i := strings.IndexByte(s, '/'); i >= 0 {
		return s[:i], s[i:]
	}
	return s, ""
}
