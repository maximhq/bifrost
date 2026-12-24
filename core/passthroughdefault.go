package bifrost

import (
	"cmp"
	"net/http"
	"strings"

	"github.com/maximhq/bifrost/core/providers/opencode"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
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
	// openAIDeploymentOps are the OpenAI calls Azure also serves per deployment
	// (https://learn.microsoft.com/en-us/azure/ai-foundry/openai/reference and reference-preview).
	openAIDeploymentOps = passthroughRoutes(http.MethodPost, "/chat/completions", "/completions", "/embeddings",
		"/audio/speech", "/audio/transcriptions", "/audio/translations", "/images/generations", "/images/edits")
	// openAISharedRoutes are the OpenAI routes Azure's /openai/v1 API serves too.
	openAISharedRoutes = joinPassthroughRoutes("", openAIDeploymentOps, openAIResponsesAndVideoOps,
		passthroughRoutes(http.MethodGet, "/models", "/models/*"))
	// openAIDefaultRoutes is relative to the API root: the provider adds "/v1" back.
	openAIDefaultRoutes = joinPassthroughRoutes("", openAISharedRoutes,
		passthroughRoutes(http.MethodPost, "/moderations", "/images/variations"))
	// azureDefaultRoutes holds the OpenAI routes under the versionless /openai/v1 API (Azure
	// serves neither moderations nor image variations), the Responses and video routes in the
	// /openai form the Azure SDK sends (the provider rewrites them onto /openai/v1), the
	// per-deployment calls, the model list and Foundry's Messages.
	azureDefaultRoutes = joinPassthroughRoutes("",
		joinPassthroughRoutes("/openai/v1", openAISharedRoutes),
		joinPassthroughRoutes("/openai", openAIResponsesAndVideoOps),
		joinPassthroughRoutes("/openai/deployments/*", openAIDeploymentOps),
		passthroughRoutes(http.MethodGet, "/openai/models"),
		passthroughRoutes(http.MethodPost, "/anthropic/v1/messages", "/anthropic/v1/messages/count_tokens"),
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
	elevenlabsDefaultRoutes = joinPassthroughRoutes("/v1",
		passthroughRoutes(http.MethodPost, "/text-to-speech/*", "/text-to-speech/*/stream", "/text-to-speech/*/with-timestamps",
			"/text-to-speech/*/stream/with-timestamps", "/text-to-dialogue", "/text-to-dialogue/stream",
			"/text-to-dialogue/with-timestamps", "/text-to-dialogue/stream/with-timestamps", "/speech-to-text",
			"/sound-generation", "/speech-to-speech/*", "/speech-to-speech/*/stream", "/audio-isolation", "/audio-isolation/stream"),
		passthroughRoutes(http.MethodGet, "/models"),
	)
	// runwareDefaultRoutes are Runware's OpenAI- and Anthropic-compatible inference routes and its
	// decision models (https://runware.ai/docs/tools/compatible-apis#decisions); its task endpoint
	// ("/" and "/v1", or no path at all) is classified by the task types in the body instead.
	runwareDefaultRoutes = passthroughRoutes(http.MethodPost, "/chat/completions", "/responses", "/messages",
		"/decisions", "/v1/chat/completions", "/v1/responses", "/v1/messages", "/v1/decisions")
)

// runwareInferenceTaskTypes are the documented Runware task types (exact casing, from the taskType
// enum at https://runware.ai/docs/models-api/task-polling) that run or poll a generation, plus
// modelSearch, which reads the public model catalog. authentication, modelUpload, imageUpload,
// mediaStorage, accountManagement, training, tools, getTaskDetails, ping and every other spelling
// are management, account-wide or unclassifiable.
var runwareInferenceTaskTypes = map[string]struct{}{
	"imageInference": {}, "videoInference": {}, "audioInference": {}, "textInference": {}, "3dInference": {},
	"caption": {}, "controlNetPreprocess": {}, "imageMasking": {}, "promptEnhance": {}, "removeBackground": {},
	"upscale": {}, "vectorize": {}, "getResponse": {}, "modelSearch": {},
}

// passthroughMethodOverrideHeaders are the headers some APIs (Google's among them) read to run a
// call as another method than the one it was sent with; the relay drops the same set.
var passthroughMethodOverrideHeaders = [...]string{"x-http-method-override", "x-http-method", "x-method-override"}

// passthroughDefaultRefuses reports whether the inference-only default refuses req. It applies
// when the caller holds a virtual key (read from the settled grant, never from a header) and runs
// only when the provider has no passthrough policy. The ChatGPT Codex and Google Cloud Code surfaces
// on the caller's own sign-in token pass; an unrooted path, a method override and a host the caller named are refused
// on every provider, custom ones included, so the upstream runs the checked operation at the
// configured destination; a custom provider (which opts in with its own policy) is otherwise left
// alone, and a built-in one forwards only the inference routes of its base type at baseURL. Time O(R*S + H + U)
// for the R routes of the base type, S path segments, H forwarded headers and U bytes of baseURL; no allocation except
// for a Runware task body, which is parsed once.
func passthroughDefaultRefuses(ctx *schemas.BifrostContext, custom *schemas.CustomProviderConfig, baseProvider schemas.ModelProvider, baseURL string, req *schemas.BifrostPassthroughRequest) bool {
	if !callerHoldsVirtualKey(ctx) || passthroughCallerCredentialTrusted(ctx, baseProvider, req) {
		return false
	}
	if passthroughVirtualKeyForbidden(ctx, req) != "" {
		return true
	}
	return custom == nil && !passthroughInferenceRouteAllowed(baseProvider, baseURL, req)
}

// passthroughVirtualKeyForbidden returns what a virtual-key caller must remove from req whatever the
// route: an unrooted path, a method override or a host it named itself. Empty means none.
func passthroughVirtualKeyForbidden(ctx *schemas.BifrostContext, req *schemas.BifrostPassthroughRequest) string {
	switch {
	case req.Path != "" && req.Path[0] != '/':
		return "the path must start with /"
	case passthroughCarriesMethodOverride(ctx, req):
		return "remove the method override header, which would run another operation than the one checked"
	case req.UpstreamURL != "":
		return "remove the upstream host override; virtual keys reach only the provider's configured host"
	}
	return ""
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

// passthroughCallerCredentialTrusted reports whether req is a vendor surface sent on the caller's own
// credential, the one passthrough request no operator credential is at stake in and no policy
// governs: a fixed host and one of its listed operations by exact method and whole path
// (passthroughCallerCredentialRoute), the transport skipped key selection (a reserved context key
// plugins cannot write) after taking the caller's token, which goes upstream in Authorization (or, on
// OpenCode, in whichever key header the caller's SDK uses), and no method override.
func passthroughCallerCredentialTrusted(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, req *schemas.BifrostPassthroughRequest) bool {
	if ctx == nil || !passthroughCallerCredentialRoute(baseProvider, req) {
		return false
	}
	if skip, _ := ctx.Value(schemas.BifrostContextKeySkipKeySelection).(bool); !skip || passthroughCarriesMethodOverride(ctx, req) {
		return false
	}
	for name, value := range req.SafeHeaders {
		if value == "" {
			continue
		}
		if strings.EqualFold(name, "authorization") || (isOpenCodeProvider(baseProvider) && opencode.IsPassthroughCredentialHeader(name)) {
			return true
		}
	}
	return false
}

// isOpenCodeProvider reports whether provider is one of the two OpenCode services.
func isOpenCodeProvider(provider schemas.ModelProvider) bool {
	return provider == schemas.OpencodeGo || provider == schemas.OpencodeZen
}

// passthroughCallerCredentialRoute reports whether req names an operation of a surface that takes
// the caller's own credential: ChatGPT Codex on OpenAI, Cloud Code on Gemini, model calls on OpenCode.
func passthroughCallerCredentialRoute(baseProvider schemas.ModelProvider, req *schemas.BifrostPassthroughRequest) bool {
	switch baseProvider {
	case schemas.OpenAI:
		return req.UpstreamURL == schemas.ChatGPTUpstreamURL &&
			((req.Method == http.MethodPost && req.Path == schemas.ChatGPTCodexResponsesPath) ||
				(req.Method == http.MethodGet && req.Path == schemas.ChatGPTCodexModelsPath))
	case schemas.Gemini:
		return (req.UpstreamURL == schemas.CloudCodeUpstreamURL || req.UpstreamURL == schemas.CloudCodeDailyUpstreamURL) &&
			req.Method == http.MethodPost &&
			(req.Path == schemas.CloudCodeGeneratePath || req.Path == schemas.CloudCodeStreamGeneratePath)
	case schemas.OpencodeGo, schemas.OpencodeZen:
		call, ok := opencode.ParsePassthroughPath(req.Path)
		return ok && call.Provider == baseProvider && req.UpstreamURL == schemas.OpenCodeUpstreamURL && req.Method == http.MethodPost
	}
	return false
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
// Bedrock and SageMaker forward only their runtime operations, so they are inference by nature. A provider
// outside the table forwards nothing.
func passthroughInferenceRouteAllowed(provider schemas.ModelProvider, baseURL string, req *schemas.BifrostPassthroughRequest) bool {
	switch provider {
	case schemas.Bedrock, schemas.SageMaker:
		return true
	case schemas.OpenAI:
		return req.APIVersion == "" && matchPassthroughDefaultRoutes(openAIDefaultRoutes, req.Method, trimPassthroughVersionSegment(req.Path))
	case schemas.Azure:
		return req.APIVersion == "" && matchPassthroughDefaultRoutes(azureDefaultRoutes, req.Method, req.Path)
	case schemas.Anthropic:
		return req.APIVersion == "" && matchPassthroughDefaultRoutes(anthropicDefaultRoutes, req.Method, req.Path)
	case schemas.Elevenlabs:
		return req.APIVersion == "" && matchPassthroughDefaultRoutes(elevenlabsDefaultRoutes, req.Method, req.Path)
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
	case schemas.Runware:
		if req.APIVersion != "" {
			return false
		}
		if req.Path == "" || req.Path == "/" || req.Path == "/v1" {
			return req.Method == http.MethodPost && runwareTasksAreInference(req.Body)
		}
		return matchPassthroughDefaultRoutes(runwareDefaultRoutes, req.Method, req.Path)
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

// runwareTasksAreInference reports whether a Runware task body, a JSON array of tasks (the only
// envelope Runware documents), runs only inference task types. An empty, unparsable or streamed
// (nil) body, a bare object and an empty array are not classifiable and are refused.
func runwareTasksAreInference(body []byte) bool {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	if !root.IsArray() {
		return false
	}
	tasks, ok := 0, true
	root.ForEach(func(_, task gjson.Result) bool {
		tasks++
		ok = runwareTaskIsInference(task)
		return ok
	})
	return ok && tasks > 0
}

// runwareTaskIsInference reports whether task is an object with exactly one taskType key, in any
// letter case, holding a string that names an inference task type. A repeated key could show the
// gate one task type and a case-insensitive upstream parser another.
func runwareTaskIsInference(task gjson.Result) bool {
	if !task.IsObject() {
		return false
	}
	seen := 0
	taskType := ""
	task.ForEach(func(key, value gjson.Result) bool {
		if !strings.EqualFold(key.String(), "taskType") {
			return true
		}
		seen++
		if value.Type != gjson.String {
			seen = 2
			return false
		}
		taskType = value.Str
		return seen == 1
	})
	if seen != 1 {
		return false
	}
	_, ok := runwareInferenceTaskTypes[taskType]
	return ok
}

// newPassthroughDefaultRouteNotAllowedError names the refused route and what to change.
func newPassthroughDefaultRouteNotAllowedError(ctx *schemas.BifrostContext, provider schemas.ModelProvider, requestType schemas.RequestType, req *schemas.BifrostPassthroughRequest) schemas.BifrostError {
	return newPassthroughRouteRefusal(ctx, provider, requestType, req, "passthrough route %s %s is not allowed for virtual keys on provider %s: a provider without a passthrough policy forwards only inference routes to virtual keys; to allow this route, add it to the provider's passthrough allowed routes")
}

// cutPassthroughDefaultSegment splits s at its first "/", keeping the "/" on the remainder.
func cutPassthroughDefaultSegment(s string) (string, string) {
	if i := strings.IndexByte(s, '/'); i >= 0 {
		return s[:i], s[i:]
	}
	return s, ""
}
