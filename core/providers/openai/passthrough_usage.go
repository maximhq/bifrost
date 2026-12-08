package openai

import (
	"bytes"
	"mime/multipart"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ClassifyPassthroughPath maps an OpenAI-shaped passthrough request to the Bifrost request type its
// method and path address. path is the stripped request path (a query string is ignored). Only POST
// generates: any other method on a generation route (GET /v1/chat/completions lists stored
// completions, GET /videos reads a job) returns "", as do paths with no typed equivalent. The one
// exception is the /containers collection, a create on POST and a list on GET. Usage extraction and
// passthrough log parsing both dispatch on this, so they never disagree on what a request is.
func ClassifyPassthroughPath(method, path string) schemas.RequestType {
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	if !strings.EqualFold(method, "POST") {
		if strings.EqualFold(method, "GET") && strings.HasSuffix(path, "/containers") {
			return schemas.ContainerListRequest
		}
		return ""
	}

	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		return schemas.ChatCompletionRequest
	case strings.HasSuffix(path, "/completions"):
		return schemas.TextCompletionRequest
	case strings.HasSuffix(path, "/responses"):
		return schemas.ResponsesRequest
	case strings.HasSuffix(path, "/responses/compact"):
		return schemas.CompactionRequest
	case strings.HasSuffix(path, "/embeddings"):
		return schemas.EmbeddingRequest
	case strings.HasSuffix(path, "/audio/speech"):
		return schemas.SpeechRequest
	case strings.HasSuffix(path, "/audio/transcriptions"),
		strings.HasSuffix(path, "/audio/translations"):
		return schemas.TranscriptionRequest
	case strings.HasSuffix(path, "/images/generations"):
		return schemas.ImageGenerationRequest
	case strings.HasSuffix(path, "/images/edits"):
		return schemas.ImageEditRequest
	case strings.HasSuffix(path, "/images/variations"):
		return schemas.ImageVariationRequest
	case strings.Contains(path, "/video"):
		return schemas.VideoGenerationRequest
	case strings.HasSuffix(path, "/containers"):
		// Retrieve/delete use /containers/{id} and never match this suffix.
		return schemas.ContainerCreateRequest
	}
	return ""
}

// EnsurePassthroughStreamUsage returns the body to send upstream for a streamed passthrough
// request, with stream_options.include_usage set to true when the request is a streamed chat or
// text completion. Those two APIs only emit a usage frame when the request asks for one, and the
// usage frame is the only place a stream reports what it consumed. The typed routes always ask
// (see the chat and text completion stream requests); this gives the passthrough route the same
// behavior, so a streamed call is metered whatever the caller put in the body. The client sees
// the standard trailing usage chunk it would get by asking for it.
//
// Any other request is returned unchanged: a non-POST, a route other than chat or text
// completions (Responses streams carry usage on their own), a non-streamed body, a chat with
// data_sources, or a body that is not a JSON object. The input slice is never modified.
func EnsurePassthroughStreamUsage(method, path string, body []byte) []byte {
	switch ClassifyPassthroughPath(method, path) {
	case schemas.ChatCompletionRequest, schemas.TextCompletionRequest:
	default:
		return body
	}
	// A JSON object starts with "{" after optional whitespace. Checking that byte keeps a
	// body that is left unchanged from being copied just to learn its type.
	if trimmed := bytes.TrimLeft(body, " \t\r\n"); len(trimmed) == 0 || trimmed[0] != '{' || !gjson.ValidBytes(body) {
		return body
	}
	if gjson.GetBytes(body, "stream").Type != gjson.True {
		return body
	}
	if gjson.GetBytes(body, "stream_options.include_usage").Type == gjson.True {
		return body
	}
	// A chat that brings its own data sources (Azure OpenAI On Your Data) is served by a
	// surface that does not take stream_options, so its body is sent as the caller wrote it.
	if gjson.GetBytes(body, "data_sources").Exists() {
		return body
	}
	updated, err := sjson.SetBytes(body, "stream_options.include_usage", true)
	if err != nil {
		return body
	}
	return updated
}

// ExtractOpenAIPassthroughUsage extracts usage from a passthrough response payload. method is the
// HTTP method (used to bill only generation routes); path is the stripped request path; reqBody is
// the original request body (needed for speech char count and image/video parameters); body is a
// single SSE data event (streaming) or the full response body (non-streaming).
func ExtractOpenAIPassthroughUsage(method, path string, reqBody, body []byte) *schemas.BifrostPassthroughUsage {
	switch ClassifyPassthroughPath(method, path) {
	case schemas.ChatCompletionRequest, schemas.TextCompletionRequest:
		return ExtractOAIChatUsage(body)
	case schemas.ResponsesRequest:
		u := extractOAIResponsesUsage(body)
		recordPassthroughContainerSessions(u, reqBody, body)
		if u != nil && u.LLMUsage != nil {
			recordImageGenToolModel(u.LLMUsage.ToolUsage, reqBody)
		}
		return u
	case schemas.EmbeddingRequest:
		return extractOAIEmbeddingUsage(body)
	case schemas.SpeechRequest:
		return extractOAISpeechUsage(reqBody)
	case schemas.TranscriptionRequest:
		return extractOAITranscriptionUsage(body)
	case schemas.ImageGenerationRequest, schemas.ImageEditRequest, schemas.ImageVariationRequest:
		return extractOAIImageUsage(reqBody, body)
	case schemas.VideoGenerationRequest:
		return extractOAIVideoUsage(reqBody)
	case schemas.ContainerCreateRequest, schemas.ContainerListRequest:
		// extractOAIContainerUsage disambiguates create (billable) from list (free) by response shape.
		return extractOAIContainerUsage(body)
	}
	return nil
}

func HasOpenAIPassthroughUsage(event []byte) bool {
	return providerUtils.GetJSONField(event, "usage").Exists() ||
		providerUtils.GetJSONField(event, "response.usage").Exists()
}

// ExtractOpenAIPassthroughResponseID returns the response ID a passthrough payload names, read
// with a field lookup and no full unmarshal. body is the full response body (non-streaming) or a
// single SSE data event. A chat or text completion body, and every chunk of its stream, carries
// the ID at the top level. A Responses body carries it at the top level, and a Responses stream
// nests the response under each lifecycle event. "" for routes whose payloads name no response.
func ExtractOpenAIPassthroughResponseID(method, path string, body []byte) string {
	return passthroughResponseID(ClassifyPassthroughPath(method, path), body)
}

func passthroughResponseID(requestType schemas.RequestType, body []byte) string {
	switch requestType {
	case schemas.ChatCompletionRequest, schemas.TextCompletionRequest:
		return providerUtils.GetJSONField(body, "id").Str
	case schemas.ResponsesRequest:
		if id := providerUtils.GetJSONField(body, "response.id").Str; id != "" {
			return id
		}
		// Only the response object itself names the response at the top level; other stream
		// events carry item or part IDs there.
		if providerUtils.GetJSONField(body, "object").Str == "response" {
			return providerUtils.GetJSONField(body, "id").Str
		}
	}
	return ""
}

// passthroughResponseIDProbes bounds how many leading stream events are checked for a response
// ID. Chat chunks and Responses lifecycle events name it from the first event, so a stream that
// has not named one by then is not going to, and the remaining events skip the lookup.
const passthroughResponseIDProbes = 8

// OpenAIPassthroughStreamObserver follows a passthrough SSE stream for its usage and for the ID
// of the response it carries, without retaining the body. The ID is read independently of usage,
// so a stream that reports no usage frame still names its response.
type OpenAIPassthroughStreamObserver struct {
	method      string
	path        string
	requestBody []byte
	requestType schemas.RequestType
	responseID  string
	probes      int
}

// NewOpenAIPassthroughStreamObserver starts observing the stream a passthrough request opened.
// requestBody is the body usage extraction reads (providerUtils.PassthroughUsageRequestBody).
func NewOpenAIPassthroughStreamObserver(method, path string, requestBody []byte) *OpenAIPassthroughStreamObserver {
	return &OpenAIPassthroughStreamObserver{
		method:      method,
		path:        path,
		requestBody: requestBody,
		requestType: ClassifyPassthroughPath(method, path),
	}
}

// wantsResponseID reports whether the next event should still be checked for a response ID.
func (o *OpenAIPassthroughStreamObserver) wantsResponseID() bool {
	if o.responseID != "" || o.probes >= passthroughResponseIDProbes {
		return false
	}
	switch o.requestType {
	case schemas.ChatCompletionRequest, schemas.TextCompletionRequest, schemas.ResponsesRequest:
		return true
	}
	return false
}

// HasInfo is the cheap gate for events worth observing: those that carry usage, and the leading
// events of a stream whose response has not been named yet.
func (o *OpenAIPassthroughStreamObserver) HasInfo(event []byte) bool {
	return o.wantsResponseID() || HasOpenAIPassthroughUsage(event)
}

// Observe records one event and returns its usage, if any.
func (o *OpenAIPassthroughStreamObserver) Observe(event []byte) *schemas.BifrostPassthroughUsage {
	if o.wantsResponseID() {
		o.probes++
		o.responseID = passthroughResponseID(o.requestType, event)
	}
	if !HasOpenAIPassthroughUsage(event) {
		return nil
	}
	return ExtractOpenAIPassthroughUsage(o.method, o.path, o.requestBody, event)
}

// Finalize names the response the stream carried on the final response.
func (o *OpenAIPassthroughStreamObserver) Finalize(resp *schemas.BifrostPassthroughResponse) {
	resp.ResponseID = o.responseID
}

// ResponseID returns the ID the stream has named so far, or "" before it has. It is the
// PassthroughStreamParams.ResponseID hook, which stamps the ID on forwarded chunks so it survives
// a stream that ends without a final response.
func (o *OpenAIPassthroughStreamObserver) ResponseID() string {
	return o.responseID
}

// EndsOpenAIPassthroughStream reports whether a passthrough SSE event ends a Responses API stream.
// Chat Completions chunks carry no top-level type, so they never match.
func EndsOpenAIPassthroughStream(event []byte) bool {
	switch providerUtils.GetJSONField(event, "type").Str {
	case "response.completed", "response.failed", "response.incomplete", "error":
		return true
	}
	return false
}

// ---- video generation ----
const openAIVideoDefaultSeconds = 4

func extractOAIVideoUsage(reqBody []byte) *schemas.BifrostPassthroughUsage {
	secs := openAIVideoDefaultSeconds
	if len(reqBody) > 0 {
		// JSON body: OpenAI documents `seconds` as a top-level request field. gjson .Float()
		// handles both the numeric and string forms the API accepts.
		if v := providerUtils.GetJSONField(reqBody, "seconds"); v.Exists() && v.Float() > 0 {
			secs = int(v.Float())
		} else if form := parseMultipartFormValues(reqBody); form != nil {
			// Multipart body (binary asset upload): `seconds` rides as a form field.
			if v := firstFormValue(form, "seconds"); v != "" {
				if f, parseErr := strconv.ParseFloat(v, 64); parseErr == nil && f > 0 {
					secs = int(f)
				}
			}
		}
	}
	return &schemas.BifrostPassthroughUsage{VideoSeconds: &secs}
}

// parseMultipartFormValues sniffs the multipart boundary from the first line of body and returns
// the parsed form values, or nil when body is not multipart/form-data (e.g. JSON). OpenAI sends
// /v1/images/{edits,variations} and binary-asset video requests as multipart; their scalar
// params (seconds, size, quality, n) ride along as form fields.
func parseMultipartFormValues(body []byte) map[string][]string {
	if len(body) == 0 {
		return nil
	}
	firstLine, _, _ := bytes.Cut(body, []byte("\n"))
	boundary := strings.TrimRight(strings.TrimPrefix(string(firstLine), "--"), "\r")
	if boundary == "" {
		return nil
	}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	form, err := mr.ReadForm(32 << 20)
	if err != nil {
		return nil
	}
	// ReadForm spills parts over maxMemory to temp files; clean them up. form.Value is held in
	// memory and stays valid after RemoveAll (which only purges spilled file parts).
	defer form.RemoveAll()
	return form.Value
}

func firstFormValue(form map[string][]string, key string) string {
	if v := form[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// ---- chat / text completions ----
// BifrostLLMUsage is OpenAI-compatible so we can unmarshal directly.

type oaiChatUsageWrapper struct {
	Usage       *schemas.BifrostLLMUsage `json:"usage"`
	ServiceTier *string                  `json:"service_tier"`
}

func ExtractOAIChatUsage(body []byte) *schemas.BifrostPassthroughUsage {
	if len(body) == 0 {
		return nil
	}
	var w oaiChatUsageWrapper
	if err := sonic.Unmarshal(body, &w); err != nil || w.Usage == nil || w.Usage.TotalTokens == 0 {
		return nil
	}
	u := &schemas.BifrostPassthroughUsage{LLMUsage: w.Usage}
	if w.ServiceTier != nil {
		t := schemas.BifrostServiceTier(*w.ServiceTier)
		u.ServiceTier = &t
	}
	return u
}

// ---- responses API ----
// A single wrapper handles both response formats in one unmarshal pass:
//   - streaming: "response.completed" event nests usage under "response"
//   - non-streaming: usage sits at the top level
//   - tool_usage is a sibling of usage in both
type oaiResponsesWrapper struct {
	Response *struct {
		Usage       *schemas.ResponsesResponseUsage `json:"usage"`
		ToolUsage   *schemas.ToolUsage              `json:"tool_usage"`
		ServiceTier *string                         `json:"service_tier"`
	} `json:"response"`
	Usage       *schemas.ResponsesResponseUsage `json:"usage"`
	ToolUsage   *schemas.ToolUsage              `json:"tool_usage"`
	ServiceTier *string                         `json:"service_tier"`
}

func extractOAIResponsesUsage(body []byte) *schemas.BifrostPassthroughUsage {
	if len(body) == 0 {
		return nil
	}

	var w oaiResponsesWrapper
	if err := sonic.Unmarshal(body, &w); err != nil {
		return nil
	}

	// Streaming takes priority: nested under "response" with a non-zero total.
	ru, toolUsage, tier := w.Usage, w.ToolUsage, w.ServiceTier
	if w.Response != nil && w.Response.Usage != nil && w.Response.Usage.TotalTokens > 0 {
		ru, toolUsage, tier = w.Response.Usage, w.Response.ToolUsage, w.Response.ServiceTier
	}
	if ru == nil || ru.TotalTokens == 0 {
		return nil
	}
	ru.ToolUsage = toolUsage
	return buildOAIResponsesUsage(ru, tier)
}

func buildOAIResponsesUsage(ru *schemas.ResponsesResponseUsage, serviceTier *string) *schemas.BifrostPassthroughUsage {
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     ru.InputTokens,
		CompletionTokens: ru.OutputTokens,
		TotalTokens:      ru.TotalTokens,
	}
	if ru.InputTokensDetails != nil {
		usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  ru.InputTokensDetails.CachedReadTokens,
			CachedWriteTokens: ru.InputTokensDetails.CachedWriteTokens,
		}
	}
	if ru.OutputTokensDetails != nil {
		usage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{
			ReasoningTokens: ru.OutputTokensDetails.ReasoningTokens,
		}
		if ru.OutputTokensDetails.NumSearchQueries != nil {
			usage.CompletionTokensDetails.NumSearchQueries = ru.OutputTokensDetails.NumSearchQueries
		}
	}
	usage.ToolUsage = ru.ToolUsage.DeepCopy()
	u := &schemas.BifrostPassthroughUsage{LLMUsage: usage}
	if serviceTier != nil {
		t := schemas.BifrostServiceTier(*serviceTier)
		u.ServiceTier = &t
	}
	return u
}

// ---- embeddings ----
// Embeddings are not typically streamed; body is plain JSON.

func extractOAIEmbeddingUsage(body []byte) *schemas.BifrostPassthroughUsage {
	if len(body) == 0 {
		return nil
	}
	var w oaiChatUsageWrapper
	if err := sonic.Unmarshal(body, &w); err != nil || w.Usage == nil || w.Usage.TotalTokens == 0 {
		return nil
	}
	return &schemas.BifrostPassthroughUsage{LLMUsage: w.Usage}
}

// ---- speech (TTS) ----
// Response is binary audio; pricing is based on input character count from the request.

func extractOAISpeechUsage(reqBody []byte) *schemas.BifrostPassthroughUsage {
	if len(reqBody) == 0 {
		return nil
	}
	var req OpenAISpeechRequest
	if err := sonic.Unmarshal(reqBody, &req); err != nil || req.Input == "" {
		return nil
	}
	return &schemas.BifrostPassthroughUsage{
		AudioInputChars: len([]rune(req.Input)),
	}
}

// ---- transcription / translation ----

type oaiTranscriptionResponseWrapper struct {
	Usage    *schemas.TranscriptionUsage `json:"usage"`
	Duration float64                     `json:"duration"` // seconds fallback for older models
}

func extractOAITranscriptionUsage(body []byte) *schemas.BifrostPassthroughUsage {
	var r oaiTranscriptionResponseWrapper
	if err := sonic.Unmarshal(body, &r); err != nil {
		return nil
	}
	u := &schemas.BifrostPassthroughUsage{}
	if r.Usage != nil && r.Usage.TotalTokens != nil && *r.Usage.TotalTokens > 0 {
		promptTokens := 0
		if r.Usage.InputTokens != nil {
			promptTokens = *r.Usage.InputTokens
		}
		u.LLMUsage = &schemas.BifrostLLMUsage{
			PromptTokens: promptTokens,
			TotalTokens:  *r.Usage.TotalTokens,
		}
		if r.Usage.InputTokenDetails != nil {
			u.AudioTokenDetails = &schemas.TranscriptionUsageInputTokenDetails{
				AudioTokens: r.Usage.InputTokenDetails.AudioTokens,
				TextTokens:  r.Usage.InputTokenDetails.TextTokens,
			}
		}
		if r.Usage.Seconds != nil {
			u.AudioSeconds = new(int(*r.Usage.Seconds))
		}
	} else if r.Duration > 0 {
		u.AudioSeconds = new(int(r.Duration))
	}
	if u.LLMUsage == nil && u.AudioSeconds == nil {
		return nil
	}
	return u
}

// ---- image generation / edit / variation ----
// Size, Quality, N come from the request body; usage/data count from the response.

func extractOAIImageUsage(reqBody, body []byte) *schemas.BifrostPassthroughUsage {
	u := &schemas.BifrostPassthroughUsage{}

	// Request body: size, quality, n. /v1/images/{edits,variations} are sent as
	// multipart/form-data (binary image upload) with these as form fields; /v1/images/generations
	// (and JSON-mode edits) carry them as a JSON OpenAIImageGenerationRequest.
	if len(reqBody) > 0 {
		var size, quality string
		var n int
		if form := parseMultipartFormValues(reqBody); form != nil {
			size = firstFormValue(form, "size")
			quality = firstFormValue(form, "quality")
			if v := firstFormValue(form, "n"); v != "" {
				if parsed, err := strconv.Atoi(v); err == nil {
					n = parsed
				}
			}
		} else {
			var req OpenAIImageGenerationRequest
			if err := sonic.Unmarshal(reqBody, &req); err == nil {
				if req.Size != nil {
					size = *req.Size
				}
				if req.Quality != nil {
					quality = *req.Quality
				}
				if req.N != nil {
					n = *req.N
				}
			}
		}
		if size != "" {
			u.ImageSize = size
		}
		if quality != "" {
			u.ImageQuality = quality
		}
		if n > 0 {
			if u.ImageUsage == nil {
				u.ImageUsage = &schemas.ImageUsage{}
			}
			if u.ImageUsage.OutputTokensDetails == nil {
				u.ImageUsage.OutputTokensDetails = &schemas.ImageTokenDetails{}
			}
			u.ImageUsage.OutputTokensDetails.NImages = n
		}
	}

	// Response body: use OpenAIImageStreamResponse (streaming SSE event) or fall back to
	// plain JSON for non-streaming passthrough routes.
	if len(body) > 0 {
		var resp OpenAIImageStreamResponse
		if err := sonic.Unmarshal(body, &resp); err == nil {
			if resp.Usage != nil {
				u.ImageUsage = resp.Usage
			}
			if resp.Size != "" && u.ImageSize == "" {
				u.ImageSize = resp.Size
			}
			if resp.Quality != "" && u.ImageQuality == "" {
				u.ImageQuality = resp.Quality
			}
		}
		// Mirror the native path (populateOutputImageCount): count delivered images from
		// the `data` array when the request didn't specify n and no token usage was
		// returned (e.g. DALL·E, which has no usage block).
		if dataLen := int(providerUtils.GetJSONField(body, "data.#").Int()); dataLen > 0 {
			if u.ImageUsage == nil {
				u.ImageUsage = &schemas.ImageUsage{}
			}
			if u.ImageUsage.OutputTokensDetails == nil {
				u.ImageUsage.OutputTokensDetails = &schemas.ImageTokenDetails{}
			}
			if u.ImageUsage.OutputTokensDetails.NImages == 0 {
				u.ImageUsage.OutputTokensDetails.NImages = dataLen
			}
		}
	}

	if u.ImageUsage == nil {
		u.ImageUsage = &schemas.ImageUsage{}
	}
	// Populate LLMUsage from image token counts so logs show token totals.
	if u.ImageUsage.TotalTokens > 0 {
		u.LLMUsage = &schemas.BifrostLLMUsage{
			PromptTokens:     u.ImageUsage.InputTokens,
			CompletionTokens: u.ImageUsage.OutputTokens,
			TotalTokens:      u.ImageUsage.TotalTokens,
		}
	}
	return u
}

// ---- containers (code interpreter sessions) ----
// Only the create call (POST /v1/containers) is billable — a flat per-session fee priced
// under the synthetic "container-{memory_limit}" model key (falling back to "container").
// The collection path also serves list (GET /v1/containers), so disambiguate by response
// shape: a create returns a single {"object":"container", "id":...} object, while a list
// returns {"object":"list", "data":[...]}. Retrieve/delete hit /containers/{id} and never
// reach this extractor. Containers are never streamed, so body is plain JSON.

func extractOAIContainerUsage(body []byte) *schemas.BifrostPassthroughUsage {
	if len(body) == 0 {
		return nil
	}
	var resp struct {
		Object      string `json:"object"`
		ID          string `json:"id"`
		MemoryLimit string `json:"memory_limit"`
	}
	if err := sonic.Unmarshal(body, &resp); err != nil {
		return nil
	}
	// Bill only a created container (single object), not list/other shapes.
	if resp.Object != "container" || resp.ID == "" {
		return nil
	}
	identifier := "container"
	if resp.MemoryLimit != "" {
		identifier = "container-" + resp.MemoryLimit
	}
	return &schemas.BifrostPassthroughUsage{ContainerIdentifier: identifier}
}
