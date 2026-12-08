package openai_test

import (
	"bytes"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// multipartBody builds a multipart/form-data body with the given fields, matching what the
// video passthrough extractor sniffs (boundary on the first line).
func multipartBody(t *testing.T, fields map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatalf("WriteField: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return buf.Bytes()
}

func TestExtractOpenAIPassthroughUsage(t *testing.T) {
	tests := []struct {
		name    string
		method  string
		path    string
		reqBody string
		body    string
		check   func(t *testing.T, u *schemas.BifrostPassthroughUsage)
	}{
		{
			name: "chat completions usage + service tier",
			path: "/v1/chat/completions",
			body: `{"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15},"service_tier":"default"}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				mustLLM(t, u, 10, 5, 15)
				if u.ServiceTier == nil || *u.ServiceTier != schemas.BifrostServiceTierDefault {
					t.Fatalf("service tier = %v, want default", u.ServiceTier)
				}
			},
		},
		{
			name:  "chat completions zero usage -> nil",
			path:  "/v1/chat/completions",
			body:  `{"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
			check: mustNil,
		},
		{
			name:  "chat completions content delta (no usage) -> nil",
			path:  "/v1/chat/completions",
			body:  `{"choices":[{"delta":{"content":"hi"}}]}`,
			check: mustNil,
		},
		{
			name: "responses top-level usage with reasoning + search queries",
			path: "/v1/responses",
			body: `{"usage":{"input_tokens":20,"output_tokens":8,"total_tokens":28,"output_tokens_details":{"reasoning_tokens":3,"num_search_queries":2}}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				mustLLM(t, u, 20, 8, 28)
				d := u.LLMUsage.CompletionTokensDetails
				if d == nil || d.ReasoningTokens != 3 {
					t.Fatalf("reasoning tokens = %v, want 3", d)
				}
				if d.NumSearchQueries == nil || *d.NumSearchQueries != 2 {
					t.Fatalf("num search queries = %v, want 2", d.NumSearchQueries)
				}
			},
		},
		{
			name: "responses nested response.usage",
			path: "/v1/responses",
			body: `{"response":{"usage":{"input_tokens":20,"output_tokens":8,"total_tokens":28}}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				mustLLM(t, u, 20, 8, 28)
			},
		},
		{
			name: "embeddings",
			path: "/v1/embeddings",
			body: `{"usage":{"prompt_tokens":12,"total_tokens":12}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.LLMUsage == nil || u.LLMUsage.PromptTokens != 12 || u.LLMUsage.TotalTokens != 12 {
					t.Fatalf("embeddings usage = %+v", u)
				}
			},
		},
		{
			name:    "speech char count from request",
			path:    "/v1/audio/speech",
			reqBody: `{"input":"héllo"}`, // 5 runes
			body:    "",
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.AudioInputChars != 5 {
					t.Fatalf("audio input chars = %+v, want 5", u)
				}
			},
		},
		{
			name: "transcription token usage",
			path: "/v1/audio/transcriptions",
			body: `{"usage":{"type":"tokens","input_tokens":4,"total_tokens":10,"input_token_details":{"audio_tokens":3,"text_tokens":1},"seconds":2}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.LLMUsage == nil || u.LLMUsage.PromptTokens != 4 || u.LLMUsage.TotalTokens != 10 {
					t.Fatalf("transcription usage = %+v", u)
				}
				if u.AudioTokenDetails == nil || u.AudioTokenDetails.AudioTokens != 3 {
					t.Fatalf("audio token details = %+v", u.AudioTokenDetails)
				}
				if u.AudioSeconds == nil || *u.AudioSeconds != 2 {
					t.Fatalf("audio seconds = %v, want 2", u.AudioSeconds)
				}
			},
		},
		{
			name: "transcription duration fallback",
			path: "/v1/audio/transcriptions",
			body: `{"duration":3}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.AudioSeconds == nil || *u.AudioSeconds != 3 {
					t.Fatalf("audio seconds = %+v, want 3", u)
				}
			},
		},
		{
			name: "image generation response usage",
			path: "/v1/images/generations",
			body: `{"usage":{"input_tokens":5,"output_tokens":100,"total_tokens":105}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.ImageUsage == nil || u.ImageUsage.TotalTokens != 105 {
					t.Fatalf("image usage = %+v", u)
				}
				if u.LLMUsage == nil || u.LLMUsage.TotalTokens != 105 {
					t.Fatalf("image llm usage = %+v", u.LLMUsage)
				}
			},
		},
		{
			name:    "image variation count from request n",
			path:    "/v1/images/variations",
			reqBody: `{"n":2}`,
			body:    `{"data":[{"b64_json":"x"},{"b64_json":"y"}]}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.ImageUsage == nil || u.ImageUsage.OutputTokensDetails == nil ||
					u.ImageUsage.OutputTokensDetails.NImages != 2 {
					t.Fatalf("image NImages = %+v", u)
				}
			},
		},
		{
			name: "video seconds default (no body)",
			path: "/v1/videos",
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != 4 {
					t.Fatalf("video seconds = %+v, want default 4", u)
				}
			},
		},
		{
			name: "container create with memory limit",
			path: "/v1/containers",
			body: `{"object":"container","id":"cntr_1","memory_limit":"1g"}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.ContainerIdentifier != "container-1g" {
					t.Fatalf("container id = %+v, want container-1g", u)
				}
			},
		},
		{
			name: "container create without memory limit",
			path: "/v1/containers",
			body: `{"object":"container","id":"cntr_1"}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.ContainerIdentifier != "container" {
					t.Fatalf("container id = %+v, want container", u)
				}
			},
		},
		{
			name:  "container list -> nil (not billable)",
			path:  "/v1/containers",
			body:  `{"object":"list","data":[{"object":"container","id":"c1"}]}`,
			check: mustNil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method := tt.method
			if method == "" {
				method = "POST"
			}
			u := openai.ExtractOpenAIPassthroughUsage(method, tt.path, []byte(tt.reqBody), []byte(tt.body))
			tt.check(t, u)
		})
	}
}

func TestExtractOpenAIPassthroughUsage_VideoMultipartSeconds(t *testing.T) {
	reqBody := multipartBody(t, map[string]string{"seconds": "6"})
	u := openai.ExtractOpenAIPassthroughUsage("POST", "/v1/videos", reqBody, nil)
	if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != 6 {
		t.Fatalf("video seconds = %+v, want 6", u)
	}
}

// A multipart video request whose body is only a BodySource (a Go SDK or plugin caller, no parsed
// Form) bills the seconds it sends, not the default: the usage body is read from the source.
func TestExtractOpenAIPassthroughUsage_VideoSourceOnlySeconds(t *testing.T) {
	var src bytes.Buffer
	w := multipart.NewWriter(&src)
	file, err := w.CreateFormFile("input_reference", "ref.png")
	if err != nil {
		t.Fatal(err)
	}
	file.Write(bytes.Repeat([]byte("png"), 1<<10)) //nolint:errcheck
	if err := w.WriteField("seconds", "12"); err != nil {
		t.Fatal(err)
	}
	w.Close() //nolint:errcheck
	req := &schemas.BifrostPassthroughRequest{Method: "POST", Path: "/v1/videos", BodySource: schemas.NewBytesBodySource(src.Bytes())}
	u := openai.ExtractOpenAIPassthroughUsage("POST", "/v1/videos", providerUtils.PassthroughUsageRequestBody(req), nil)
	if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != 12 {
		t.Fatalf("source-only video seconds = %+v, want 12", u)
	}
}

// Video usage is billable only on POST. GET (list/retrieve) and DELETE must not accrue
// per-second video usage even though the path contains "/videos".
func TestExtractOpenAIPassthroughUsage_VideoNonPOSTNotBilled(t *testing.T) {
	for _, method := range []string{"GET", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			if u := openai.ExtractOpenAIPassthroughUsage(method, "/v1/videos", nil, nil); u != nil {
				t.Fatalf("%s /v1/videos = %+v, want nil", method, u)
			}
		})
	}
}

// JSON create-video bodies carry `seconds` as a top-level field (numeric or string).
func TestExtractOpenAIPassthroughUsage_VideoJSONSeconds(t *testing.T) {
	for _, body := range []string{`{"seconds":12}`, `{"seconds":"12"}`} {
		u := openai.ExtractOpenAIPassthroughUsage("POST", "/v1/videos", []byte(body), nil)
		if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != 12 {
			t.Fatalf("video seconds for %s = %+v, want 12", body, u)
		}
	}
}

// /v1/images/variations is multipart/form-data; size/quality/n ride as form fields.
func TestExtractOpenAIPassthroughUsage_ImageMultipartParams(t *testing.T) {
	reqBody := multipartBody(t, map[string]string{"size": "1024x1024", "quality": "high", "n": "3"})
	u := openai.ExtractOpenAIPassthroughUsage("POST", "/v1/images/variations", reqBody, nil)
	if u == nil {
		t.Fatal("expected usage, got nil")
	}
	if u.ImageSize != "1024x1024" {
		t.Fatalf("image size = %q, want 1024x1024", u.ImageSize)
	}
	if u.ImageQuality != "high" {
		t.Fatalf("image quality = %q, want high", u.ImageQuality)
	}
	if u.ImageUsage == nil || u.ImageUsage.OutputTokensDetails == nil ||
		u.ImageUsage.OutputTokensDetails.NImages != 3 {
		t.Fatalf("image NImages = %+v, want 3", u)
	}
}

func TestHasOpenAIPassthroughUsage(t *testing.T) {
	tests := []struct {
		name  string
		event string
		want  bool
	}{
		{"top-level usage", `{"usage":{"total_tokens":5}}`, true},
		{"nested response.usage", `{"response":{"usage":{"total_tokens":5}}}`, true},
		{"content delta", `{"choices":[{"delta":{"content":"hi"}}]}`, false},
		{"ping", `{"type":"ping"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := openai.HasOpenAIPassthroughUsage([]byte(tt.event)); got != tt.want {
				t.Fatalf("HasOpenAIPassthroughUsage = %v, want %v", got, tt.want)
			}
		})
	}
}

// ---- shared assertion helpers ----

func mustNil(t *testing.T, u *schemas.BifrostPassthroughUsage) {
	t.Helper()
	if u != nil {
		t.Fatalf("expected nil usage, got %+v", u)
	}
}

func mustLLM(t *testing.T, u *schemas.BifrostPassthroughUsage, prompt, completion, total int) {
	t.Helper()
	if u == nil || u.LLMUsage == nil {
		t.Fatalf("expected LLMUsage, got %+v", u)
	}
	if u.LLMUsage.PromptTokens != prompt || u.LLMUsage.CompletionTokens != completion || u.LLMUsage.TotalTokens != total {
		t.Fatalf("LLMUsage = {prompt:%d completion:%d total:%d}, want {%d %d %d}",
			u.LLMUsage.PromptTokens, u.LLMUsage.CompletionTokens, u.LLMUsage.TotalTokens, prompt, completion, total)
	}
}

func TestExtractOpenAIPassthroughUsage_ResponsesTopLevelToolUsage(t *testing.T) {
	for name, body := range map[string]string{
		"non-streaming":      `{"tool_usage":{"web_search":{"num_requests":3}},"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`,
		"response.completed": `{"type":"response.completed","response":{"tool_usage":{"web_search":{"num_requests":3}},"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			u := openai.ExtractOpenAIPassthroughUsage("POST", "/v1/responses", nil, []byte(body))
			if u == nil || u.LLMUsage == nil || u.LLMUsage.ToolUsage == nil || u.LLMUsage.ToolUsage.WebSearch == nil || u.LLMUsage.ToolUsage.WebSearch.NumRequests != 3 {
				t.Fatalf("tool_usage web search = %+v, want 3", u)
			}
		})
	}
}

func TestClassifyPassthroughPath(t *testing.T) {
	tests := []struct {
		method string
		path   string
		want   schemas.RequestType
	}{
		{"POST", "/v1/chat/completions", schemas.ChatCompletionRequest},
		{"POST", "/openai/deployments/gpt-4o/chat/completions?api-version=2024-10-21", schemas.ChatCompletionRequest},
		{"POST", "/v1/completions", schemas.TextCompletionRequest},
		{"POST", "/v1/responses", schemas.ResponsesRequest},
		{"POST", "/backend-api/codex/responses", schemas.ResponsesRequest},
		{"POST", "/v1/embeddings", schemas.EmbeddingRequest},
		{"POST", "/v1/audio/speech", schemas.SpeechRequest},
		{"POST", "/v1/audio/transcriptions", schemas.TranscriptionRequest},
		{"POST", "/v1/audio/translations", schemas.TranscriptionRequest},
		{"POST", "/v1/images/generations", schemas.ImageGenerationRequest},
		{"POST", "/v1/images/edits", schemas.ImageEditRequest},
		{"POST", "/v1/images/variations", schemas.ImageVariationRequest},
		{"POST", "/v1/videos", schemas.VideoGenerationRequest},
		{"GET", "/v1/videos/video_123", ""},
		{"POST", "/v1/containers", schemas.ContainerCreateRequest},
		{"GET", "/v1/containers", schemas.ContainerListRequest},
		{"GET", "/v1/containers/cntr_1", ""},
		{"GET", "/v1/models", ""},
		{"POST", "/v1/responses/resp_1/cancel", ""},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			if got := openai.ClassifyPassthroughPath(tt.method, tt.path); got != tt.want {
				t.Fatalf("ClassifyPassthroughPath(%q, %q) = %q, want %q", tt.method, tt.path, got, tt.want)
			}
		})
	}
}

// TestClassifyPassthroughPathMethods pins the classification of every route under every HTTP method.
// Only POST generates: GET /v1/chat/completions lists stored completions, GET on /videos or
// /containers reads, and DELETE/PUT/PATCH never create, so none of them is the typed request.
// The one method-dependent collection, /containers, is a create on POST and a list on GET.
func TestClassifyPassthroughPathMethods(t *testing.T) {
	methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "post"}
	routes := []struct {
		path   string
		onPost schemas.RequestType
	}{
		{"/v1/chat/completions", schemas.ChatCompletionRequest},
		{"/v1/completions", schemas.TextCompletionRequest},
		{"/v1/responses", schemas.ResponsesRequest},
		{"/v1/embeddings", schemas.EmbeddingRequest},
		{"/v1/audio/speech", schemas.SpeechRequest},
		{"/v1/audio/transcriptions", schemas.TranscriptionRequest},
		{"/v1/audio/translations", schemas.TranscriptionRequest},
		{"/v1/images/generations", schemas.ImageGenerationRequest},
		{"/v1/images/edits", schemas.ImageEditRequest},
		{"/v1/images/variations", schemas.ImageVariationRequest},
		{"/v1/videos", schemas.VideoGenerationRequest},
		{"/v1/containers", schemas.ContainerCreateRequest},
		{"/v1/models", ""},
	}
	for _, route := range routes {
		for _, method := range methods {
			want := schemas.RequestType("")
			switch {
			case strings.EqualFold(method, "POST"):
				want = route.onPost
			case method == "GET" && route.path == "/v1/containers":
				want = schemas.ContainerListRequest
			}
			t.Run(method+" "+route.path, func(t *testing.T) {
				if got := openai.ClassifyPassthroughPath(method, route.path); got != want {
					t.Fatalf("ClassifyPassthroughPath(%q, %q) = %q, want %q", method, route.path, got, want)
				}
			})
		}
	}
}

func TestEndsOpenAIPassthroughStream(t *testing.T) {
	cases := map[string]bool{
		`{"type":"response.completed","response":{}}`:                 true,
		`{"type":"response.failed","response":{}}`:                    true,
		`{"type":"response.incomplete","response":{}}`:                true,
		`{"type":"error","message":"boom"}`:                           true,
		`{"type":"response.output_text.delta","delta":"hi"}`:          false,
		`{"type":"response.created","response":{}}`:                   false,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`:           false,
		`{"choices":[],"usage":{"prompt_tokens":1,"total_tokens":2}}`: false,
		`[DONE]`: false,
	}
	for event, want := range cases {
		if got := openai.EndsOpenAIPassthroughStream([]byte(event)); got != want {
			t.Errorf("EndsOpenAIPassthroughStream(%s) = %v, want %v", event, got, want)
		}
	}
}

func BenchmarkEndsOpenAIPassthroughStream(b *testing.B) {
	events := map[string][]byte{
		"delta":     []byte(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hello"}`),
		"completed": []byte(`{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}}`),
		"chat":      []byte(`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"}}]}`),
	}
	for name, event := range events {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				openai.EndsOpenAIPassthroughStream(event)
			}
		})
	}
}

// A streamed chat or text completion only reports usage when the request asks
// for it with stream_options.include_usage. The typed routes always ask; the
// passthrough route asks too, so a streamed passthrough call is metered the same
// way whatever the caller put in the body.
func TestEnsurePassthroughStreamUsage(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		body   string
		want   string
	}{
		{
			name:   "streamed chat without stream_options",
			method: "POST", path: "/v1/chat/completions",
			body: `{"model":"gpt-4o","stream":true,"messages":[]}`,
			want: `{"model":"gpt-4o","stream":true,"messages":[],"stream_options":{"include_usage":true}}`,
		},
		{
			name:   "streamed chat with include_usage false",
			method: "POST", path: "/v1/chat/completions",
			body: `{"model":"gpt-4o","stream":true,"stream_options":{"include_usage":false,"include_obfuscation":false}}`,
			want: `{"model":"gpt-4o","stream":true,"stream_options":{"include_usage":true,"include_obfuscation":false}}`,
		},
		{
			name:   "streamed chat that already asks is untouched",
			method: "POST", path: "/v1/chat/completions?api-version=1",
			body: `{"stream": true, "stream_options": {"include_usage": true}}`,
			want: `{"stream": true, "stream_options": {"include_usage": true}}`,
		},
		{
			name:   "streamed text completion",
			method: "POST", path: "/v1/completions",
			body: `{"model":"gpt-3.5-turbo-instruct","prompt":"hi","stream":true}`,
			want: `{"model":"gpt-3.5-turbo-instruct","prompt":"hi","stream":true,"stream_options":{"include_usage":true}}`,
		},
		{
			name:   "a chat that brings its own data sources is untouched",
			method: "POST", path: "/openai/deployments/gpt-4o/chat/completions",
			body: `{"stream":true,"messages":[],"data_sources":[{"type":"azure_search","parameters":{}}]}`,
			want: `{"stream":true,"messages":[],"data_sources":[{"type":"azure_search","parameters":{}}]}`,
		},
		{
			name:   "non-streamed chat is untouched",
			method: "POST", path: "/v1/chat/completions",
			body: `{"model":"gpt-4o","messages":[]}`,
			want: `{"model":"gpt-4o","messages":[]}`,
		},
		{
			name:   "stream false is untouched",
			method: "POST", path: "/v1/chat/completions",
			body: `{"model":"gpt-4o","stream":false}`,
			want: `{"model":"gpt-4o","stream":false}`,
		},
		{
			name:   "responses streams always carry usage",
			method: "POST", path: "/v1/responses",
			body: `{"model":"gpt-4o","stream":true}`,
			want: `{"model":"gpt-4o","stream":true}`,
		},
		{
			name:   "a GET on the chat route is untouched",
			method: "GET", path: "/v1/chat/completions",
			body: `{"stream":true}`,
			want: `{"stream":true}`,
		},
		{
			name:   "a body that is not a JSON object is untouched",
			method: "POST", path: "/v1/chat/completions",
			body: `--boundary`,
			want: `--boundary`,
		},
		{
			name:   "an empty body is untouched",
			method: "POST", path: "/v1/chat/completions",
			body: ``,
			want: ``,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := []byte(tt.body)
			got := openai.EnsurePassthroughStreamUsage(tt.method, tt.path, in)
			if string(got) != tt.want {
				t.Fatalf("body = %s, want %s", got, tt.want)
			}
			if string(in) != tt.body {
				t.Fatalf("the caller's body was modified in place: %s", in)
			}
		})
	}
}

// The request handed to a provider is reused across retries and fallbacks, so
// the usage option is applied to a copy and the caller's request keeps its body.
func TestWithPassthroughStreamUsage_LeavesCallerRequestUntouched(t *testing.T) {
	original := `{"model":"gpt-4o","stream":true}`
	req := &schemas.BifrostPassthroughRequest{Method: "POST", Path: "/v1/chat/completions", Body: []byte(original)}

	upstream := openai.WithPassthroughStreamUsage(req)
	if upstream == req {
		t.Fatal("expected a copy of the request when the body changes")
	}
	if got, want := string(upstream.Body), `{"model":"gpt-4o","stream":true,"stream_options":{"include_usage":true}}`; got != want {
		t.Fatalf("upstream body = %s, want %s", got, want)
	}
	if string(req.Body) != original {
		t.Fatalf("caller body changed: %s", req.Body)
	}
	if upstream.Method != req.Method || upstream.Path != req.Path {
		t.Fatal("the copy must keep the request's other fields")
	}

	unchanged := &schemas.BifrostPassthroughRequest{Method: "POST", Path: "/v1/embeddings", Body: []byte(`{"input":"x"}`)}
	if openai.WithPassthroughStreamUsage(unchanged) != unchanged {
		t.Fatal("a request that needs no change must be returned as is")
	}
	streamed := &schemas.BifrostPassthroughRequest{Method: "POST", Path: "/v1/chat/completions", BodySource: schemas.NewBytesBodySource([]byte("x"))}
	if openai.WithPassthroughStreamUsage(streamed) != streamed {
		t.Fatal("a request with a streamed body source must be returned as is")
	}
}

// BenchmarkEnsurePassthroughStreamUsage measures the body check a streamed passthrough
// request goes through: the body that gets the option, and the bodies left as they are.
func BenchmarkEnsurePassthroughStreamUsage(b *testing.B) {
	messages := `"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"` + strings.Repeat("hello world ", 200) + `"}]`
	cases := map[string]struct{ path, body string }{
		"streamed chat, option added":  {"/v1/chat/completions", `{"model":"gpt-4o","stream":true,` + messages + `}`},
		"streamed chat, already asked": {"/v1/chat/completions", `{"model":"gpt-4o","stream":true,"stream_options":{"include_usage":true},` + messages + `}`},
		"non-streamed chat":            {"/v1/chat/completions", `{"model":"gpt-4o",` + messages + `}`},
		"another route":                {"/v1/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`},
	}
	for name, tc := range cases {
		body := []byte(tc.body)
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				_ = openai.EnsurePassthroughStreamUsage("POST", tc.path, body)
			}
		})
	}
}

func TestExtractOpenAIPassthroughResponseID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
		want   string
	}{
		{"chat unary", "POST", "/v1/chat/completions", `{"id":"chatcmpl-unary-1","object":"chat.completion","choices":[]}`, "chatcmpl-unary-1"},
		{"chat stream chunk", "POST", "/v1/chat/completions", `{"id":"chatcmpl-stream-1","object":"chat.completion.chunk","choices":[{"delta":{"content":"hi"}}]}`, "chatcmpl-stream-1"},
		{"text completion", "POST", "/v1/completions", `{"id":"cmpl-1","object":"text_completion","choices":[]}`, "cmpl-1"},
		{"responses unary", "POST", "/v1/responses", `{"id":"resp_unary_1","object":"response","output":[]}`, "resp_unary_1"},
		{"responses stream created", "POST", "/backend-api/codex/responses", `{"type":"response.created","response":{"id":"resp_stream_1","object":"response"}}`, "resp_stream_1"},
		{"responses stream completed", "POST", "/v1/responses", `{"type":"response.completed","response":{"id":"resp_stream_1","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, "resp_stream_1"},
		// An item event's top-level id names the item, not the response.
		{"responses stream item event", "POST", "/v1/responses", `{"type":"response.output_item.added","id":"evt_1","item":{"id":"msg_1"}}`, ""},
		{"embeddings carry no response id", "POST", "/v1/embeddings", `{"id":"ignored","data":[]}`, ""},
		{"GET is not a generation", "GET", "/v1/chat/completions", `{"id":"chatcmpl-1"}`, ""},
		{"empty body", "POST", "/v1/responses", ``, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := openai.ExtractOpenAIPassthroughResponseID(tc.method, tc.path, []byte(tc.body)); got != tc.want {
				t.Fatalf("ExtractOpenAIPassthroughResponseID = %q, want %q", got, tc.want)
			}
		})
	}
}

// observePassthroughStream feeds events through the observer the way StreamPassthrough does: an
// event reaches Observe only when the gate passes it, and the last non-nil usage is kept.
func observePassthroughStream(o *openai.OpenAIPassthroughStreamObserver, events []string) (*schemas.BifrostPassthroughResponse, int) {
	final := &schemas.BifrostPassthroughResponse{}
	observed := 0
	for _, event := range events {
		if !o.HasInfo([]byte(event)) {
			continue
		}
		observed++
		if usage := o.Observe([]byte(event)); usage != nil {
			final.PassthroughUsage = usage
		}
	}
	o.Finalize(final)
	return final, observed
}

func TestOpenAIPassthroughStreamObserver(t *testing.T) {
	t.Run("responses stream names the response and reports usage", func(t *testing.T) {
		final, observed := observePassthroughStream(
			openai.NewOpenAIPassthroughStreamObserver("POST", "/backend-api/codex/responses", nil),
			[]string{
				`{"type":"response.created","response":{"id":"resp_1","object":"response"}}`,
				`{"type":"response.output_text.delta","delta":"hi"}`,
				`{"type":"response.output_text.delta","delta":" there"}`,
				`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
			},
		)
		if final.ResponseID != "resp_1" {
			t.Fatalf("ResponseID = %q, want resp_1", final.ResponseID)
		}
		if final.PassthroughUsage == nil || final.PassthroughUsage.LLMUsage == nil || final.PassthroughUsage.LLMUsage.TotalTokens != 15 {
			t.Fatalf("usage = %+v, want total 15", final.PassthroughUsage)
		}
		// The ID is on the first event, so the deltas are skipped by the gate as before.
		if observed != 2 {
			t.Fatalf("observed %d events, want 2 (created and completed)", observed)
		}
	})

	t.Run("chat stream without a usage frame still names the response", func(t *testing.T) {
		final, _ := observePassthroughStream(
			openai.NewOpenAIPassthroughStreamObserver("POST", "/v1/chat/completions", nil),
			[]string{
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"delta":{"content":"hi"}}]}`,
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"delta":{},"finish_reason":"stop"}]}`,
			},
		)
		if final.ResponseID != "chatcmpl-1" {
			t.Fatalf("ResponseID = %q, want chatcmpl-1", final.ResponseID)
		}
		if final.PassthroughUsage != nil {
			t.Fatalf("usage = %+v, want none", final.PassthroughUsage)
		}
	})

	t.Run("a stream that never names a response stops being probed", func(t *testing.T) {
		events := make([]string, 0, 40)
		for range 40 {
			events = append(events, `{"type":"response.output_text.delta","delta":"x"}`)
		}
		final, observed := observePassthroughStream(
			openai.NewOpenAIPassthroughStreamObserver("POST", "/v1/responses", nil), events,
		)
		if final.ResponseID != "" {
			t.Fatalf("ResponseID = %q, want empty", final.ResponseID)
		}
		if observed != 8 {
			t.Fatalf("observed %d events, want the 8 leading probes only", observed)
		}
	})

	t.Run("routes with no response id are never probed", func(t *testing.T) {
		_, observed := observePassthroughStream(
			openai.NewOpenAIPassthroughStreamObserver("POST", "/v1/images/generations", nil),
			[]string{`{"type":"image_generation.partial_image","b64_json":"AAAA"}`, `{"type":"image_generation.partial_image","b64_json":"BBBB"}`},
		)
		if observed != 0 {
			t.Fatalf("observed %d events, want 0", observed)
		}
	})
}

// BenchmarkOpenAIPassthroughStreamObserver measures the per-stream cost of following a Responses
// passthrough stream of 200 events for usage ("before": the gate and extractor the provider used
// directly) against following it for usage and the response ID ("after": the observer).
func BenchmarkOpenAIPassthroughStreamObserver(b *testing.B) {
	events := make([][]byte, 0, 200)
	events = append(events, []byte(`{"type":"response.created","response":{"id":"resp_1","object":"response"}}`))
	for range 198 {
		events = append(events, []byte(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"token "}`))
	}
	events = append(events, []byte(`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":16466,"output_tokens":45,"total_tokens":16511}}}`))
	const method, path = "POST", "/backend-api/codex/responses"

	b.Run("before", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, event := range events {
				if openai.HasOpenAIPassthroughUsage(event) {
					_ = openai.ExtractOpenAIPassthroughUsage(method, path, nil, event)
				}
			}
		}
	})
	b.Run("after", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			o := openai.NewOpenAIPassthroughStreamObserver(method, path, nil)
			for _, event := range events {
				if o.HasInfo(event) {
					_ = o.Observe(event)
				}
			}
			o.Finalize(&schemas.BifrostPassthroughResponse{})
		}
	})
}
