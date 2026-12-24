package integrations

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	"github.com/maximhq/bifrost/core/providers/elevenlabs"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/opencode"
	"github.com/maximhq/bifrost/core/providers/sagemaker"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/passthroughparse"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// PassthroughRouter is a catch-all router that forwards all requests directly
// to the provider without matching against known route patterns.
type PassthroughRouter struct {
	*GenericRouter
}

var apiVersionSegment = regexp.MustCompile(`^v\d+((alpha|beta)\d*)?$`)

// passthroughQueryStreams reports a GET that asks for SSE in its query, such as resuming an interaction with ?stream=true.
func passthroughQueryStreams(method, rawQuery string) bool {
	if method != fasthttp.MethodGet {
		return false
	}
	q, err := url.ParseQuery(rawQuery)
	return err == nil && strings.EqualFold(q.Get("stream"), "true")
}

// passthroughSafeQuery is the query a passthrough forwards upstream. Google APIs (Gemini, Vertex AI, OpenCode's Gemini paths) read an API
// key from ?key= as well as from x-goog-api-key, which PassthroughSafeHeaders drops, so on those upstreams the
// caller's key parameter is dropped too (as the Gemini Live upgrade drops it from the routing query): the key
// Bifrost selected is the only credential the provider sees. Every other parameter is kept as sent, in order.
// Other upstreams, and a query with no key parameter, get the query back unchanged without allocating.
func passthroughSafeQuery(baseProvider schemas.ModelProvider, rawQuery string) string {
	if (baseProvider != schemas.Gemini && baseProvider != schemas.Vertex && baseProvider != schemas.OpencodeGo && baseProvider != schemas.OpencodeZen) || rawQuery == "" ||
		(!strings.Contains(rawQuery, "key") && !strings.Contains(rawQuery, "%")) {
		return rawQuery
	}
	found := false
	for param := range strings.SplitSeq(rawQuery, "&") {
		if isKeyQueryParam(param) {
			found = true
			break
		}
	}
	if !found {
		return rawQuery
	}
	var kept strings.Builder
	kept.Grow(len(rawQuery))
	for param := range strings.SplitSeq(rawQuery, "&") {
		if isKeyQueryParam(param) {
			continue
		}
		if kept.Len() > 0 {
			kept.WriteByte('&')
		}
		kept.WriteString(param)
	}
	return kept.String()
}

// maxEncodedKeyName is the longest spelling of the name key, every letter percent-encoded (%6B%65%79).
const maxEncodedKeyName = len("%6B%65%79")

// isKeyQueryParam reports a query parameter named key, its name percent-decoded as the upstream decodes it. A longer
// name cannot decode to key, so it is never unescaped (no allocation).
func isKeyQueryParam(param string) bool {
	name, _, _ := strings.Cut(param, "=")
	if len(name) > maxEncodedKeyName {
		return false
	}
	if strings.Contains(name, "%") {
		if decoded, err := url.QueryUnescape(name); err == nil {
			name = decoded
		}
	}
	return name == "key"
}

// stripPassthroughPrefix removes the first configured prefix that matches path at a segment
// boundary and returns the remainder as a rooted path. A prefix only matches when it ends the
// path or is followed by "/", so "/genai_passthrough/v1" never matches
// "/genai_passthrough/v1@host/x" or "/genai_passthrough/v1beta1foo/x"; the shorter
// "/genai_passthrough" prefix is tried in turn. ok is false when nothing matches, which the
// router treats as no route rather than forwarding an unanchored remainder. The second result
// is the version segment the matched prefix ends with ("v1beta1"), empty when it ends with none.
func stripPassthroughPrefix(path string, prefixes []string) (string, string, bool) {
	for _, prefix := range prefixes {
		rest, found := strings.CutPrefix(path, prefix)
		if !found {
			continue
		}
		apiVersion := prefix[strings.LastIndexByte(prefix, '/')+1:]
		if !apiVersionSegment.MatchString(apiVersion) {
			apiVersion = ""
		}
		if rest == "" {
			return "/", apiVersion, true
		}
		if strings.HasPrefix(rest, "/") {
			return rest, apiVersion, true
		}
	}
	return "", "", false
}

// validatePassthroughPath rejects a path a provider could misread; the rules are shared with the
// relay data plane in lib.ValidatePassthroughPath.
func validatePassthroughPath(p string) error {
	return lib.ValidatePassthroughPath(p)
}

// NewPassthroughRouter creates a passthrough-only router for any prefix/provider combo.
func NewPassthroughRouter(
	client *bifrost.Bifrost,
	handlerStore lib.HandlerStore,
	accessResolver AccessResolver,
	logger schemas.Logger,
	cfg *PassthroughConfig,
) *PassthroughRouter {
	if cfg == nil {
		cfg = &PassthroughConfig{}
	}
	return &PassthroughRouter{
		GenericRouter: NewGenericRouter(client, handlerStore, accessResolver, nil, cfg, logger),
	}
}

// NewAnthropicPassthroughRouter creates a passthrough router for /anthropic_passthrough.
func NewAnthropicPassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider: schemas.Anthropic,
		StripPrefix: []string{
			"/anthropic_passthrough",
		},
	})
}

// NewOpenAIPassthroughRouter creates a passthrough router for /openai_passthrough.
func NewOpenAIPassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider: schemas.OpenAI,
		StripPrefix: []string{
			"/openai_passthrough",
		},
	})
}

// chatGPTUpstreamURL is the ChatGPT backend, the only OpenAI upstream that accepts a caller's ChatGPT sign-in token.
const chatGPTUpstreamURL = schemas.ChatGPTUpstreamURL

const (
	chatGPTPassthroughPrefix  = "/chatgpt_passthrough"
	chatGPTCodexModelsPath    = schemas.ChatGPTCodexModelsPath
	chatGPTCodexResponsesPath = schemas.ChatGPTCodexResponsesPath

	// ChatGPTCodexResponsesRoute is the Codex responses route. A POST streams over HTTP; a
	// WebSocket upgrade on the same path is served by the Codex WebSocket relay.
	ChatGPTCodexResponsesRoute = chatGPTPassthroughPrefix + chatGPTCodexResponsesPath
	// ChatGPTCodexResponsesWebSocketURL is the upstream the Codex WebSocket relay dials.
	ChatGPTCodexResponsesWebSocketURL = "wss://chatgpt.com" + chatGPTCodexResponsesPath
)

// IsChatGPTBearer reports whether an Authorization header value carries a ChatGPT sign-in
// token, the only credential the Codex routes forward to chatgpt.com.
func IsChatGPTBearer(authHeader string) bool {
	return isChatGPTBearer(authHeader)
}

// ResolveChatGPTPassthroughProvider applies the provider rule of the HTTP Codex routes to
// another transport: x-model-provider may only be absent or name OpenAI. It returns the HTTP
// status to refuse with when the header names anything else.
func ResolveChatGPTPassthroughProvider(ctx *fasthttp.RequestCtx, store lib.HandlerStore) (schemas.ModelProvider, int, error) {
	provider, err := getPassthroughProvider(ctx, store, schemas.OpenAI, false)
	if err != nil {
		if errors.Is(err, errPassthroughNotEnabled) {
			return "", fasthttp.StatusForbidden, err
		}
		return "", fasthttp.StatusBadRequest, err
	}
	return provider, 0, nil
}

// NewChatGPTCodexTurn builds the passthrough request for one Codex responses turn that arrived
// as a WebSocket response.create frame, under the rules the HTTP route applies to a POST: the
// model is read strictly from the frame, the caller's ChatGPT token is the upstream credential
// so key selection is skipped, and plugins that rewrite text get the Responses body rewriter.
// The frame is the request body as sent; nothing is re-encoded.
func NewChatGPTCodexTurn(bifrostCtx *schemas.BifrostContext, frame []byte, safeHeaders map[string]string) (*schemas.BifrostPassthroughRequest, error) {
	model, _, err := parsePassthroughBody("application/json", frame)
	if err != nil {
		return nil, err
	}
	bifrostCtx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
	req := &schemas.BifrostPassthroughRequest{
		Method:       fasthttp.MethodPost,
		Path:         chatGPTCodexResponsesPath,
		UpstreamURL:  chatGPTUpstreamURL,
		Body:         frame,
		SafeHeaders:  safeHeaders,
		Provider:     schemas.OpenAI,
		BaseProvider: schemas.OpenAI,
		Model:        model,
	}
	registerPassthroughTextRewriters(bifrostCtx, passthroughparse.Classify(schemas.OpenAI, model, req.Method, req.Path))
	return req, nil
}

// NewChatGPTPassthroughRouter creates a passthrough router for /chatgpt_passthrough.
// Restricted to the Codex model list and responses endpoints, the two routes Codex calls
// through a gateway when users sign in with ChatGPT; this is not a general-purpose
// ChatGPT backend proxy.
func NewChatGPTPassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider:    schemas.OpenAI,
		UpstreamURL: chatGPTUpstreamURL,
		// The Codex endpoint owns an event stream even when a WebSocket bridge
		// omits the HTTP stream flag. Relay incrementally without changing its body.
		StreamingPath: func(method, path string) bool {
			return method == fasthttp.MethodPost && path == chatGPTCodexResponsesPath
		},
		// The model list names and runs no model; each responses turn is still checked against the model allowlist.
		ModelFreePath: func(method, path string) bool {
			return method == fasthttp.MethodGet && path == chatGPTCodexModelsPath
		},
		// The list is trimmed to the models the caller's access allows, so the picker offers nothing a turn would refuse.
		ModelList: func(method, path string) schemas.PassthroughModelListFilter {
			if method == fasthttp.MethodGet && path == chatGPTCodexModelsPath {
				return filterCodexModelList
			}
			return nil
		},
		StripPrefix: []string{
			chatGPTPassthroughPrefix,
		},
		// The GET upgrade on the responses path is registered by the Codex WebSocket relay.
		AllowedRoutes: []PassthroughRoute{
			{Method: fasthttp.MethodGet, Path: chatGPTPassthroughPrefix + chatGPTCodexModelsPath},
			{Method: fasthttp.MethodPost, Path: ChatGPTCodexResponsesRoute},
		},
	})
}

const (
	cloudCodePassthroughPrefix      = "/cloudcode_passthrough"
	cloudCodeDailyPassthroughPrefix = "/cloudcode_daily_passthrough"
)

// NewCloudCodePassthroughRouter creates a passthrough router for /cloudcode_passthrough, which
// serves clients signed in with a Google account, such as Antigravity CLI, on Google's Cloud Code host.
func NewCloudCodePassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return newCloudCodePassthroughRouter(client, handlerStore, accessResolver, logger, cloudCodePassthroughPrefix, schemas.CloudCodeUpstreamURL)
}

// NewCloudCodeDailyPassthroughRouter creates a passthrough router for /cloudcode_daily_passthrough,
// the same surface on the daily Cloud Code host. Which host serves an account is the client's
// choice, so each has a route and a call never moves between them.
func NewCloudCodeDailyPassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return newCloudCodePassthroughRouter(client, handlerStore, accessResolver, logger, cloudCodeDailyPassthroughPrefix, schemas.CloudCodeDailyUpstreamURL)
}

// newCloudCodePassthroughRouter restricts a prefix to the two Cloud Code model calls on upstreamURL.
// The caller's Google token is the only credential that host takes, so a call without one is refused.
func newCloudCodePassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger, prefix, upstreamURL string) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider:           schemas.Gemini,
		UpstreamURL:        upstreamURL,
		CallerTokenMissing: "sign in with a Google account: this route forwards the caller's own Google access token",
		StreamingPath: func(_, path string) bool {
			return path == schemas.CloudCodeStreamGeneratePath
		},
		StripPrefix: []string{prefix},
		AllowedRoutes: []PassthroughRoute{
			{Method: fasthttp.MethodPost, Path: prefix + schemas.CloudCodeGeneratePath},
			{Method: fasthttp.MethodPost, Path: prefix + schemas.CloudCodeStreamGeneratePath},
		},
	})
}

const openCodePassthroughPrefix = "/opencode_passthrough"

// NewOpenCodePassthroughRouter creates a passthrough router for /opencode_passthrough, which serves
// clients on their own OpenCode Go or Zen account. The rest of the path is opencode.ai's own, and it
// names the service and the API of the call. Only model calls are forwarded, and only on the caller's
// key: a call without one is refused instead of using a stored key.
func NewOpenCodePassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider:           schemas.OpencodeZen,
		ProviderDetector:   detectOpenCodePassthroughProvider,
		UpstreamURL:        schemas.OpenCodeUpstreamURL,
		CallerKey:          true,
		CallerTokenMissing: "send your own OpenCode API key with x-bf-direct-key: true: this route forwards the caller's key and never uses a stored one",
		StripPrefix:        []string{openCodePassthroughPrefix},
		RouteAllowed: func(method, path string) bool {
			_, ok := opencode.ParsePassthroughPath(path)
			return ok && method == fasthttp.MethodPost
		},
	})
}

// detectOpenCodePassthroughProvider returns the OpenCode service the request path names.
func detectOpenCodePassthroughProvider(ctx *fasthttp.RequestCtx, _ string) schemas.ModelProvider {
	call, _ := opencode.ParsePassthroughPath(strings.TrimPrefix(string(ctx.Path()), openCodePassthroughPrefix))
	return call.Provider
}

// passthroughWireProvider returns the provider whose API a passthrough call speaks: for OpenCode the one
// its path names, for every other provider the provider itself.
func passthroughWireProvider(provider schemas.ModelProvider, path string) schemas.ModelProvider {
	if provider == schemas.OpencodeGo || provider == schemas.OpencodeZen {
		if call, ok := opencode.ParsePassthroughPath(path); ok {
			return call.Wire
		}
	}
	return provider
}

// NewAzurePassthroughRouter creates a passthrough router for /azure_passthrough.
func NewAzurePassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider: schemas.Azure,
		StripPrefix: []string{
			"/azure_passthrough",
		},
	})
}

// NewBedrockPassthroughRouter creates a passthrough router for /bedrock_passthrough. Unlike the
// other passthrough routers it is not a general proxy: the Bedrock provider forwards only
// InvokeAgent, knowledge-base Retrieve and ApplyGuardrail, the operations Bifrost has no native
// route for, and refuses every other path with a 400 before any request is built.
func NewBedrockPassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider: schemas.Bedrock,
		StripPrefix: []string{
			"/bedrock_passthrough",
		},
		// InvokeAgent answers with an event stream; nothing in its path or body says so.
		StreamingPath: bedrock.IsPassthroughStreamPath,
	})
}

// NewSageMakerPassthroughRouter creates a passthrough router for /sagemaker_passthrough. It forwards only
// InvokeEndpoint and InvokeEndpointWithResponseStream, for containers Bifrost has no native route for
// (TEI, LMI's own format, custom images); the endpoint in the path is the model keys and virtual keys allow.
func NewSageMakerPassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider: schemas.SageMaker,
		StripPrefix: []string{
			"/sagemaker_passthrough",
		},
		StreamingPath: sagemaker.IsPassthroughStreamPath,
		PathModel:     sagemaker.PassthroughModel,
	})
}

// NewRunwarePassthroughRouter creates a passthrough router for /runware_passthrough. Runware exposes
// a single task-based endpoint, so this forwards raw task arrays and unlocks any Runware task type
// (3D, upscaling, background removal, ...) that Bifrost does not model natively.
func NewRunwarePassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider: schemas.Runware,
		StripPrefix: []string{
			"/runware_passthrough",
		},
	})
}

// NewElevenlabsPassthroughRouter creates a passthrough router for /elevenlabs_passthrough, for the ElevenLabs
// endpoints Bifrost has no native route for. ElevenLabs names its model model_id.
func NewElevenlabsPassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider: schemas.Elevenlabs,
		StripPrefix: []string{
			"/elevenlabs_passthrough",
		},
		StreamingPath: elevenlabs.IsPassthroughStreamPath,
		BodyModelKey: func(method, path string) string {
			return "model_id"
		},
		// ElevenLabs runs its own default for a call without model_id, whatever a "model" field says.
		BodyModelKeyOnly: true,
	})
}

// NewGenAIPassthroughRouter creates a passthrough router for /genai_passthrough.
func NewGenAIPassthroughRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *PassthroughRouter {
	return NewPassthroughRouter(client, handlerStore, accessResolver, logger, &PassthroughConfig{
		Provider:         schemas.Gemini,
		ProviderDetector: detectProviderFromGenAIRequest,
		// An Interactions create names an agent (Deep Research) instead of a model; the agent is
		// what runs, so it is what key selection, model allowlists and pricing see.
		BodyModelKey: func(method, path string) string {
			if gemini.IsInteractionsCreatePath(method, path) {
				return "agent"
			}
			return ""
		},
		// Polling, deleting or cancelling an interaction runs nothing new: the model or agent was
		// checked when it was created, and the request names none.
		ModelFreePath: gemini.IsInteractionsResourcePath,
		// An Interactions path names no model, only a project, location and run id. A project named
		// "models" or "deployments" would otherwise read as a model segment.
		NoPathModel: func(method, path string) bool {
			// The substring gate keeps model calls to one scan; the exact checks run only on Interactions paths.
			return gemini.IsInteractionsPassthroughPath(path) &&
				(gemini.IsInteractionsCreatePath(method, path) || gemini.IsInteractionsResourcePath(method, path))
		},
		StripPrefix: []string{
			"/genai_passthrough/v1beta1",
			"/genai_passthrough/v1beta",
			"/genai_passthrough/v1",
			"/genai_passthrough",
		},
	})
}

// registerPassthroughTextRewriters lets plugins that change a passthrough call's text keep its raw bytes in step,
// using the same integration-owned field rules as the native route for the API the call speaks. A passthrough body
// is forwarded as received, so a route with no rewriter registers nothing and a plugin that must change its text has
// to refuse the call instead of forwarding the original bytes.
func registerPassthroughTextRewriters(ctx *schemas.BifrostContext, route passthroughparse.Route) {
	var rewriter schemas.RawRequestBodyTextRewriter
	switch route.Wire {
	case schemas.Anthropic:
		rewriter = rewriteAnthropicRawRequestBody
	case schemas.Gemini:
		rewriter = rewriteGenAIRawRequestBody
	case schemas.OpenAI:
		rewriter = openAIRawRequestBodyRewriter(route.RequestType)
	case passthroughparse.WireGeminiInteractions:
		rewriter = rewriteGeminiInteractionsRawRequestBody
	case passthroughparse.WireGeminiCloudCode:
		rewriter = rewriteCloudCodeRawRequestBody
	case schemas.Runware:
		rewriter = rewriteRunwareRawRequestBody
	case schemas.SageMaker:
		rewriter = rewriteSageMakerRawRequestBody
	case schemas.Bedrock:
		rewriter = rewriteBedrockAgentRawRequestBody
	}
	if rewriter != nil {
		ctx.SetValue(schemas.BifrostContextKeyRawRequestBodyTextRewriter, rewriter)
	}
}

// rewriteRunwareRawRequestBody applies runtime replacements to the task texts a Runware passthrough call is read for.
func rewriteRunwareRawRequestBody(rawBody []byte, replacements map[string]string) ([]byte, error) {
	return rewriteRawRequestTextFields(rawBody, replacements, collectRunwareRawRequestTextPaths)
}

// collectRunwareRawRequestTextPaths selects the texts of a Runware task array (or single task) that passthroughparse
// reads, by walking the same fields its reader does (passthroughparse.RunwareTaskTexts).
func collectRunwareRawRequestTextPaths(root gjson.Result, _ map[string]string) ([]string, error) {
	paths := make([]string, 0)
	collectTask := func(task gjson.Result, path string) {
		passthroughparse.RunwareTaskTexts(task, func(field string, _ schemas.ChatMessageRole, text gjson.Result) {
			if path != "" {
				field = path + "." + field
			}
			appendRawRequestTextPath(&paths, text, field)
		})
	}
	if root.IsObject() {
		collectTask(root, "")
		return paths, nil
	}
	root.ForEach(func(index, task gjson.Result) bool {
		collectTask(task, rawRequestArrayPath("", int(index.Int())))
		return true
	})
	return paths, nil
}

// rewriteSageMakerRawRequestBody applies runtime replacements to the texts a SageMaker invocation is read for.
func rewriteSageMakerRawRequestBody(rawBody []byte, replacements map[string]string) ([]byte, error) {
	return rewriteRawRequestTextFields(rawBody, replacements, collectSageMakerRawRequestTextPaths)
}

// collectSageMakerRawRequestTextPaths selects the texts of a SageMaker invocation that passthroughparse reads: every one
// of the OpenAI chat messages, the OpenAI completion prompt, and the string inputs of a TGI, LMI or TEI call that the
// body carries, since containers choose among them in different orders.
func collectSageMakerRawRequestTextPaths(root gjson.Result, replacements map[string]string) ([]string, error) {
	paths := make([]string, 0)
	if root.Get("messages").IsArray() {
		chatPaths, err := collectOpenAIChatRawRequestTextPaths(root, replacements)
		if err != nil {
			return nil, err
		}
		paths = append(paths, chatPaths...)
	}
	if prompt := root.Get("prompt"); prompt.Exists() && prompt.Type != gjson.Null {
		promptPaths, err := collectOpenAITextCompletionRawRequestTextPaths(root, replacements)
		if err != nil {
			return nil, err
		}
		paths = append(paths, promptPaths...)
	}
	inputs := root.Get("inputs")
	appendRawRequestTextPath(&paths, inputs, "inputs")
	if inputs.IsArray() {
		inputs.ForEach(func(index, input gjson.Result) bool {
			appendRawRequestTextPath(&paths, input, rawRequestArrayPath("inputs", int(index.Int())))
			return true
		})
	}
	return paths, nil
}

// rewriteBedrockAgentRawRequestBody applies runtime replacements to the texts a Bedrock InvokeAgent call is read for.
func rewriteBedrockAgentRawRequestBody(rawBody []byte, replacements map[string]string) ([]byte, error) {
	return rewriteRawRequestTextFields(rawBody, replacements, collectBedrockAgentRawRequestTextPaths)
}

// collectBedrockAgentRawRequestTextPaths selects the texts of an InvokeAgent body that passthroughparse reads: the
// prompt session attributes, the input text, the conversation history's text blocks, and the bodies of returned tool
// results.
func collectBedrockAgentRawRequestTextPaths(root gjson.Result, _ map[string]string) ([]string, error) {
	paths := make([]string, 0)
	root.Get("sessionState.promptSessionAttributes").ForEach(func(key, value gjson.Result) bool {
		appendRawRequestTextPath(&paths, value, rawRequestObjectPath("sessionState.promptSessionAttributes", key.String()))
		return true
	})
	appendRawRequestTextPath(&paths, root.Get("inputText"), "inputText")
	root.Get("sessionState.conversationHistory.messages").ForEach(func(messageIndex, message gjson.Result) bool {
		message.Get("content").ForEach(func(blockIndex, block gjson.Result) bool {
			path := fmt.Sprintf("sessionState.conversationHistory.messages.%d.content.%d.text", messageIndex.Int(), blockIndex.Int())
			appendRawRequestTextPath(&paths, block.Get("text"), path)
			return true
		})
		return true
	})
	root.Get("sessionState.returnControlInvocationResults").ForEach(func(resultIndex, result gjson.Result) bool {
		for _, kind := range []string{"functionResult", "apiResult"} {
			bodiesPath := fmt.Sprintf("sessionState.returnControlInvocationResults.%d.%s.responseBody", resultIndex.Int(), kind)
			result.Get(kind + ".responseBody").ForEach(func(contentType, content gjson.Result) bool {
				appendRawRequestTextPath(&paths, content.Get("body"), rawRequestObjectPath(rawRequestObjectPath(bodiesPath, contentType.String()), "body"))
				return true
			})
		}
		return true
	})
	return paths, nil
}
