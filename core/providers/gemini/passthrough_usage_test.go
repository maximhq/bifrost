package gemini_test

import (
	"testing"

	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/schemas"
)

func TestExtractGeminiPassthroughUsage(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		reqBody string
		body    string
		check   func(t *testing.T, u *schemas.BifrostPassthroughUsage)
	}{
		{
			name: "generateContent text with thinking tokens",
			path: "/v1beta/models/gemini-2.5-flash:generateContent",
			body: `{"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":30,"totalTokenCount":199,"thoughtsTokenCount":159,"promptTokensDetails":[{"modality":"TEXT","tokenCount":10}]}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				// thinking tokens fold into completion: 30 + 159 = 189
				geminiMustLLM(t, u, 10, 189, 199)
				if u.LLMUsage.CompletionTokensDetails == nil || u.LLMUsage.CompletionTokensDetails.ReasoningTokens != 159 {
					t.Fatalf("reasoning tokens = %+v, want 159", u.LLMUsage.CompletionTokensDetails)
				}
			},
		},
		{
			name: "generateContent image output -> ImageUsage",
			path: "/v1beta/models/gemini-2.0-flash:generateContent",
			body: `{"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":200,"totalTokenCount":205,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":200}]}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.ImageUsage == nil || u.ImageUsage.OutputTokensDetails == nil ||
					u.ImageUsage.OutputTokensDetails.ImageTokens != 200 {
					t.Fatalf("image usage = %+v", u)
				}
			},
		},
		{
			// Live gemini-3.1-flash-image reply with thinkingLevel high: candidatesTokenCount sits below the IMAGE detail
			name: "generateContent image output with thinking tokens",
			path: "/v1beta/models/gemini-3.1-flash-image:generateContent",
			body: `{"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":318,"totalTokenCount":698,"thoughtsTokenCount":372,"promptTokensDetails":[{"modality":"TEXT","tokenCount":8}],"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.ImageUsage == nil || u.ImageUsage.OutputTokensDetails == nil {
					t.Fatalf("image usage = %+v", u)
				}
				d := u.ImageUsage.OutputTokensDetails
				if d.ImageTokens != 1120 || d.ReasoningTokens != 372 || u.ImageUsage.OutputTokens != 690 {
					t.Fatalf("image usage = %+v, details = %+v, want 1120 image, 372 reasoning, 690 output", u.ImageUsage, d)
				}
			},
		},
		{
			name: "generateContent image output keeps the TEXT detail",
			path: "/v1beta/models/gemini-3.1-flash-image:generateContent",
			body: `{"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":418,"totalTokenCount":798,"thoughtsTokenCount":372,"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"IMAGE","tokenCount":1120}]}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.ImageUsage == nil || u.ImageUsage.OutputTokensDetails == nil {
					t.Fatalf("image usage = %+v", u)
				}
				d := u.ImageUsage.OutputTokensDetails
				if d.ImageTokens != 1120 || d.TextTokens != 100 || d.ReasoningTokens != 372 {
					t.Fatalf("details = %+v, want 1120 image, 100 text, 372 reasoning", d)
				}
			},
		},
		{
			name: "embedContent",
			path: "/v1beta/models/text-embedding-004:embedContent",
			body: `{"usageMetadata":{"promptTokenCount":7,"totalTokenCount":7}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.LLMUsage == nil || u.LLMUsage.PromptTokens != 7 || u.LLMUsage.TotalTokens != 7 {
					t.Fatalf("embedding usage = %+v", u)
				}
			},
		},
		{
			name: "predict text embedding (token_count)",
			path: "/v1/projects/p/locations/l/publishers/google/models/text-embedding-005:predict",
			body: `{"predictions":[{"embeddings":{"statistics":{"token_count":6}}}]}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.LLMUsage == nil || u.LLMUsage.PromptTokens != 6 || u.LLMUsage.TotalTokens != 6 {
					t.Fatalf("text embedding usage = %+v", u)
				}
				if u.ImageUsage != nil {
					t.Fatalf("text embedding must not be billed as image: %+v", u.ImageUsage)
				}
			},
		},
		{
			name: "predict multimodal embedding -> embedding (not image)",
			path: "/v1/projects/p/locations/l/publishers/google/models/multimodalembedding@001:predict",
			body: `{"predictions":[{"textEmbedding":[0.1,0.2],"imageEmbedding":[0.3]}]}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.LLMUsage == nil {
					t.Fatalf("multimodal embedding usage = %+v", u)
				}
				if u.ImageUsage != nil {
					t.Fatalf("multimodal embedding must not be billed as image: %+v", u.ImageUsage)
				}
			},
		},
		{
			name: "predict imagen -> per-image count from predictions",
			path: "/v1/projects/p/locations/l/publishers/google/models/imagen-3.0-generate-002:predict",
			body: `{"predictions":[{"bytesBase64Encoded":"aaa"},{"bytesBase64Encoded":"bbb"}]}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.ImageUsage == nil || u.ImageUsage.OutputTokensDetails == nil ||
					u.ImageUsage.OutputTokensDetails.NImages != 2 {
					t.Fatalf("imagen NImages = %+v, want 2", u)
				}
			},
		},
		{
			name:    "predict imagen -> sampleCount fallback when no predictions",
			path:    "/v1/projects/p/locations/l/publishers/google/models/imagen-3.0-generate-002:predict",
			reqBody: `{"parameters":{"sampleCount":3}}`,
			body:    `{}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.ImageUsage == nil || u.ImageUsage.OutputTokensDetails == nil ||
					u.ImageUsage.OutputTokensDetails.NImages != 3 {
					t.Fatalf("imagen sampleCount fallback NImages = %+v, want 3", u)
				}
			},
		},
		{
			name:    "predictLongRunning veo -> seconds from request",
			path:    "/v1beta/models/veo-3.1-generate-preview:predictLongRunning",
			reqBody: `{"parameters":{"durationSeconds":6}}`,
			body:    `{"name":"models/veo/operations/abc"}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != 6 {
					t.Fatalf("veo seconds = %+v, want 6", u)
				}
			},
		},
		{
			name:    "predictLongRunning veo -> default seconds",
			path:    "/v1beta/models/veo-3.1-generate-preview:predictLongRunning",
			reqBody: `{}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != 8 {
					t.Fatalf("veo default seconds = %+v, want 8", u)
				}
			},
		},
		{
			name: "interactions top-level usage (standard tier dropped)",
			path: "/v1beta/interactions",
			body: `{"usage":{"total_tokens":104,"total_input_tokens":7,"total_output_tokens":27,"total_thought_tokens":70,"total_cached_tokens":0},"service_tier":"standard"}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				// output + thought folded into completion: 27 + 70 = 97
				geminiMustLLM(t, u, 7, 97, 104)
				if u.LLMUsage.CompletionTokensDetails == nil || u.LLMUsage.CompletionTokensDetails.ReasoningTokens != 70 {
					t.Fatalf("reasoning tokens = %+v, want 70", u.LLMUsage.CompletionTokensDetails)
				}
				if u.ServiceTier != nil {
					t.Fatalf("standard tier should be dropped, got %v", *u.ServiceTier)
				}
			},
		},
		{
			name: "interactions nested (streaming completed) + non-standard tier",
			path: "/v1beta/interactions",
			body: `{"interaction":{"usage":{"total_tokens":50,"total_input_tokens":10,"total_output_tokens":40},"service_tier":"priority"}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				geminiMustLLM(t, u, 10, 40, 50)
				if u.ServiceTier == nil || *u.ServiceTier != "priority" {
					t.Fatalf("service tier = %v, want priority", u.ServiceTier)
				}
			},
		},
		{
			// Live code_execution run: total_tokens counts the tool use prompt tokens, which
			// Google bills as input, so they are prompt tokens here too.
			name: "interactions tool use prompt tokens are prompt tokens",
			path: "/v1beta/interactions",
			body: `{"model":"gemini-3-flash-preview","usage":{"total_tokens":1471,"total_input_tokens":339,"total_output_tokens":218,"total_tool_use_tokens":445,"total_thought_tokens":469}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				geminiMustLLM(t, u, 784, 687, 1471)
			},
		},
		{
			// Live google_search run: grounding_tool_count is the per-query search fee on Gemini 3.
			name: "interactions google search count is the search fee",
			path: "/v1beta/interactions",
			body: `{"model":"gemini-3-flash-preview","usage":{"total_tokens":332,"total_input_tokens":46,"total_output_tokens":47,"total_thought_tokens":239,"grounding_tool_count":[{"type":"google_search","count":3}]}}`,
			check: func(t *testing.T, u *schemas.BifrostPassthroughUsage) {
				geminiMustLLM(t, u, 46, 286, 332)
				if u.LLMUsage.ToolUsage == nil || u.LLMUsage.ToolUsage.WebSearch == nil || u.LLMUsage.ToolUsage.WebSearch.NumRequests != 3 {
					t.Fatalf("tool usage = %+v, want 3 web searches", u.LLMUsage.ToolUsage)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := gemini.ExtractGeminiPassthroughUsage(tt.path, []byte(tt.reqBody), []byte(tt.body))
			tt.check(t, u)
		})
	}
}

func TestHasGeminiPassthroughUsage(t *testing.T) {
	tests := []struct {
		name  string
		event string
		want  bool
	}{
		{"usageMetadata", `{"usageMetadata":{"totalTokenCount":5}}`, true},
		{"interactions top-level usage", `{"usage":{"total_tokens":5}}`, true},
		{"interactions nested", `{"interaction":{"usage":{"total_tokens":5}}}`, true},
		{"content chunk (no usage)", `{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gemini.HasGeminiPassthroughUsage([]byte(tt.event)); got != tt.want {
				t.Fatalf("HasGeminiPassthroughUsage = %v, want %v", got, tt.want)
			}
		})
	}
}

func geminiMustLLM(t *testing.T, u *schemas.BifrostPassthroughUsage, prompt, completion, total int) {
	t.Helper()
	if u == nil || u.LLMUsage == nil {
		t.Fatalf("expected LLMUsage, got %+v", u)
	}
	if u.LLMUsage.PromptTokens != prompt || u.LLMUsage.CompletionTokens != completion || u.LLMUsage.TotalTokens != total {
		t.Fatalf("LLMUsage = {prompt:%d completion:%d total:%d}, want {%d %d %d}",
			u.LLMUsage.PromptTokens, u.LLMUsage.CompletionTokens, u.LLMUsage.TotalTokens, prompt, completion, total)
	}
}

func TestClassifyPassthroughPath(t *testing.T) {
	tests := []struct {
		path string
		want schemas.RequestType
	}{
		{"/models/gemini-2.5-flash:generateContent", schemas.ResponsesRequest},
		{"/models/gemini-2.5-flash:streamGenerateContent?alt=sse", schemas.ResponsesRequest},
		{"/projects/p/locations/us-central1/publishers/google/models/gemini-2.5-pro:generateContent", schemas.ResponsesRequest},
		{"/models/gemini-2.5-flash:countTokens", schemas.CountTokensRequest},
		{"/models/text-embedding-004:embedContent", schemas.EmbeddingRequest},
		{"/models/text-embedding-004:batchEmbedContents", schemas.EmbeddingRequest},
		{"/models/imagen-4.0-generate-001:predict", schemas.ImageGenerationRequest},
		// Vertex serves embedding models on :predict too; they are embeddings, not images.
		{"/projects/p/locations/us-central1/publishers/google/models/multimodalembedding@001:predict", schemas.EmbeddingRequest},
		{"/projects/p/locations/us-central1/publishers/google/models/text-embedding-005:predict", schemas.EmbeddingRequest},
		{"/projects/p/locations/us-central1/publishers/google/models/gemini-embedding-001:predict?alt=json", schemas.EmbeddingRequest},
		{"/models/veo-3.0-generate-001:predictLongRunning", schemas.VideoGenerationRequest},
		{"/interactions", ""},
		{"/interactions/abc:cancel", ""},
		{"/models", ""},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := gemini.ClassifyPassthroughPath(tt.path); got != tt.want {
				t.Fatalf("ClassifyPassthroughPath(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestIsInteractionsPassthroughPath(t *testing.T) {
	if !gemini.IsInteractionsPassthroughPath("/v1beta/interactions?alt=sse") {
		t.Fatal("expected /interactions to be an Interactions path")
	}
	if gemini.IsInteractionsPassthroughPath("/models/gemini-2.5-flash:generateContent") {
		t.Fatal("generateContent is not an Interactions path")
	}
}

func TestInteractionsPassthroughPathKinds(t *testing.T) {
	tests := []struct {
		method, path     string
		create, resource bool
	}{
		{"POST", "/interactions", true, false},
		{"POST", "/projects/p/locations/global/interactions", true, false},
		{"POST", "/interactions?alt=sse", true, false},
		{"GET", "/interactions", false, false},
		{"GET", "/interactions/int_1", false, true},
		{"GET", "/interactions/int_1?stream=true&last_event_id=e1", false, true},
		{"DELETE", "/interactions/int_1", false, true},
		{"POST", "/interactions/int_1/cancel", false, true},
		{"POST", "/interactions/int_1:cancel", false, true},
		{"POST", "/interactions/int_1", false, false},
		{"GET", "/interactions/int_1/cancel", false, false},
		{"GET", "/interactions/int_1/other", false, false},
		{"POST", "/interactionsfoo", false, false},
		{"POST", "/models/gemini-2.5-flash:generateContent", false, false},
	}
	for _, tt := range tests {
		if got := gemini.IsInteractionsCreatePath(tt.method, tt.path); got != tt.create {
			t.Errorf("IsInteractionsCreatePath(%s %s) = %v, want %v", tt.method, tt.path, got, tt.create)
		}
		if got := gemini.IsInteractionsResourcePath(tt.method, tt.path); got != tt.resource {
			t.Errorf("IsInteractionsResourcePath(%s %s) = %v, want %v", tt.method, tt.path, got, tt.resource)
		}
	}
}

// TestInteractionsPassthroughResultReportsRun pins the Deep Research polling flow. Every read names
// the agent and reports the stored run it reads, and no read carries usage billable on the request:
// a finished run repeats its full usage on every read, so that usage rides on the job, to be settled
// once, and a repeated read reports exactly what the first did.
func TestInteractionsPassthroughResultReportsRun(t *testing.T) {
	create := &schemas.BifrostPassthroughRequest{Method: "POST", Path: "/interactions", APIVersion: "v1beta"}
	poll := &schemas.BifrostPassthroughRequest{Method: "GET", Path: "/interactions/int_run", APIVersion: "v1beta"}
	inProgress := []byte(`{"id":"int_run","agent":"deep-research-preview-04-2026","status":"in_progress"}`)
	completed := []byte(`{"id":"int_run","agent":"deep-research-preview-04-2026","status":"completed","usage":{"total_input_tokens":361700,"total_output_tokens":20000,"total_thought_tokens":13400,"total_tokens":437000}}`)

	u, model, job := gemini.InteractionsPassthroughResult(create, inProgress)
	if u != nil || model != "deep-research-preview-04-2026" {
		t.Fatalf("background create: usage=%v model=%q, want no request usage and the agent", u, model)
	}
	if job == nil || !job.Created || job.Terminal || job.ID != "int_run" || job.PollPath != "/interactions/int_run" || job.APIVersion != "v1beta" {
		t.Fatalf("background create: job=%+v, want a created, running run polled at /interactions/int_run", job)
	}

	for i := range 2 {
		u, model, job = gemini.InteractionsPassthroughResult(poll, completed)
		if u != nil || model != "deep-research-preview-04-2026" {
			t.Fatalf("completed read %d: usage=%v model=%q, want no request usage and the agent", i, u, model)
		}
		if job == nil || job.Created || !job.Terminal || job.Status != "completed" {
			t.Fatalf("completed read %d: job=%+v, want a finished run this read did not create", i, job)
		}
		if job.Usage == nil || job.Usage.LLMUsage.PromptTokens != 361700 || job.Usage.LLMUsage.CompletionTokens != 33400 || job.Usage.LLMUsage.TotalTokens != 437000 {
			t.Fatalf("completed read %d: job usage=%+v, want the run's usage", i, job.Usage)
		}
	}
}

// TestInteractionsPassthroughResultNoStoredRun pins the reads that report no stored run: a body
// with no id keeps its usage billable on the request, and a list or delete reports no job.
func TestInteractionsPassthroughResultNoStoredRun(t *testing.T) {
	create := &schemas.BifrostPassthroughRequest{Method: "POST", Path: "/interactions"}
	body := []byte(`{"model":"gemini-3.8-flash","status":"completed","usage":{"total_input_tokens":10,"total_output_tokens":5,"total_tokens":15}}`)
	if u, model, job := gemini.InteractionsPassthroughResult(create, body); u == nil || model != "gemini-3.8-flash" || job != nil {
		t.Fatalf("usage=%v model=%q job=%+v: a run with no id cannot be settled later, so the request carries its usage", u, model, job)
	}
	list := &schemas.BifrostPassthroughRequest{Method: "GET", Path: "/interactions"}
	if _, _, job := gemini.InteractionsPassthroughResult(list, []byte(`{"id":"int_x","status":"completed"}`)); job != nil {
		t.Fatalf("a list reports no run, got %+v", job)
	}
	del := &schemas.BifrostPassthroughRequest{Method: "DELETE", Path: "/interactions/int_x"}
	if _, _, job := gemini.InteractionsPassthroughResult(del, nil); job != nil {
		t.Fatalf("a delete reports no run, got %+v", job)
	}
}

// TestInteractionsPassthroughResultVertexCancel pins that a Vertex cancel reports the cancelled run
// and that its poll path keeps the project and location prefix the request was sent with.
func TestInteractionsPassthroughResultVertexCancel(t *testing.T) {
	req := &schemas.BifrostPassthroughRequest{Method: "POST", Path: "/projects/p/locations/global/interactions/int_v:cancel", APIVersion: "v1beta1"}
	_, _, job := gemini.InteractionsPassthroughResult(req, []byte(`{"id":"int_v","agent":"deep-research-preview-04-2026","status":"cancelled"}`))
	if job == nil || !job.Terminal || job.Created || job.PollPath != "/projects/p/locations/global/interactions/int_v" || job.APIVersion != "v1beta1" {
		t.Fatalf("job=%+v, want the cancelled run polled under its project path", job)
	}
}

// TestInteractionsStreamObserverReportsRun pins the streaming side. A stream that ends on
// interaction.completed reports the finished run with its usage and leaves none on the request; a
// stream cut short reports a run still going, so it is settled from a later read rather than from
// the partial usage; and a resumed stream (GET ?stream=true) reports the run without creating it.
func TestInteractionsStreamObserverReportsRun(t *testing.T) {
	created := []byte(`{"event_type":"interaction.created","interaction":{"id":"int_stream","agent":"deep-research-max-preview-04-2026","status":"in_progress"}}`)
	statusUpdate := []byte(`{"event_type":"interaction.status_update","interaction_id":"int_stream","status":"in_progress","usage":{"total_input_tokens":100,"total_output_tokens":1,"total_tokens":101}}`)
	completedEvt := []byte(`{"event_type":"interaction.completed","interaction":{"id":"int_stream","agent":"deep-research-max-preview-04-2026","status":"completed","usage":{"total_input_tokens":1000,"total_output_tokens":50,"total_tokens":1050}}}`)

	run := func(req *schemas.BifrostPassthroughRequest, events ...[]byte) *schemas.BifrostPassthroughResponse {
		o := gemini.NewInteractionsStreamObserver(req)
		resp := &schemas.BifrostPassthroughResponse{}
		for _, e := range events {
			if !gemini.HasInteractionsStreamInfo(e) {
				t.Fatalf("event skipped by the gate: %s", e)
			}
			if u := o.Observe(e); u != nil {
				resp.PassthroughUsage = u
			}
		}
		o.Finalize(resp)
		return resp
	}

	create := &schemas.BifrostPassthroughRequest{Method: "POST", Path: "/interactions"}
	resp := run(create, created, statusUpdate, completedEvt)
	if resp.PassthroughUsage != nil || resp.ServedModel != "deep-research-max-preview-04-2026" {
		t.Fatalf("finished stream: usage=%v model=%q, want no request usage and the agent", resp.PassthroughUsage, resp.ServedModel)
	}
	if job := resp.ProviderJob; job == nil || !job.Created || !job.Terminal || job.Usage == nil || job.Usage.LLMUsage.TotalTokens != 1050 {
		t.Fatalf("finished stream: job=%+v, want the created, finished run with its full usage", resp.ProviderJob)
	}

	resp = run(create, created, statusUpdate)
	if resp.PassthroughUsage != nil {
		t.Fatalf("cut stream: usage=%v, want none billed on the request", resp.PassthroughUsage)
	}
	if job := resp.ProviderJob; job == nil || job.Terminal || job.ID != "int_stream" || job.PollPath != "/interactions/int_stream" {
		t.Fatalf("cut stream: job=%+v, want a running run left for a poll to settle", resp.ProviderJob)
	}

	resume := &schemas.BifrostPassthroughRequest{Method: "GET", Path: "/interactions/int_stream"}
	resp = run(resume, completedEvt)
	if job := resp.ProviderJob; job == nil || job.Created || !job.Terminal {
		t.Fatalf("resumed stream: job=%+v, want the finished run, not created by this read", resp.ProviderJob)
	}
}

func BenchmarkInteractionsPassthroughResult(b *testing.B) {
	req := &schemas.BifrostPassthroughRequest{Method: "GET", Path: "/interactions/int_bench", APIVersion: "v1beta"}
	body := []byte(`{"id":"int_bench","agent":"deep-research-preview-04-2026","status":"completed","usage":{"total_input_tokens":361700,"total_output_tokens":20000,"total_thought_tokens":13400,"total_tokens":437000}}`)
	b.ReportAllocs()
	for b.Loop() {
		_, _, _ = gemini.InteractionsPassthroughResult(req, body)
	}
}

// TestExtractGeminiPassthroughUsage_EmbeddingPredictBilling pins that a Vertex embedding model on
// :predict is billed from its predict response (token statistics) whatever the path classifies as,
// and that an Imagen :predict is still billed per image.
func TestExtractGeminiPassthroughUsage_EmbeddingPredictBilling(t *testing.T) {
	embedding := gemini.ExtractGeminiPassthroughUsage(
		"/projects/p/locations/us-central1/publishers/google/models/text-embedding-005:predict",
		[]byte(`{"instances":[{"content":"hi"}]}`),
		[]byte(`{"predictions":[{"embeddings":{"values":[0.1,0.2],"statistics":{"token_count":7,"truncated":false}}}]}`),
	)
	if embedding == nil || embedding.LLMUsage == nil || embedding.LLMUsage.PromptTokens != 7 || embedding.LLMUsage.TotalTokens != 7 {
		t.Fatalf("embedding :predict usage = %+v, want 7 prompt/total tokens", embedding)
	}

	imagen := gemini.ExtractGeminiPassthroughUsage(
		"/models/imagen-4.0-generate-001:predict",
		[]byte(`{"instances":[{"prompt":"a fox"}],"parameters":{"sampleCount":1}}`),
		[]byte(`{"predictions":[{"bytesBase64Encoded":"aGk=","mimeType":"image/png"}]}`),
	)
	if imagen == nil || imagen.ImageUsage == nil {
		t.Fatalf("imagen :predict usage = %+v, want per-image usage", imagen)
	}
}

// TestInteractionsStreamObserverPricesSearchesWithStreamModel pins that a completed frame without
// a model is priced with the model the stream reported earlier: three searches on a Gemini 3 run
// bill three units, not one.
func TestInteractionsStreamObserverPricesSearchesWithStreamModel(t *testing.T) {
	created := []byte(`{"event_type":"interaction.created","interaction":{"id":"int_s","model":"gemini-3-flash-preview","status":"in_progress"}}`)
	completed := []byte(`{"event_type":"interaction.completed","interaction":{"id":"int_s","status":"completed","usage":{"total_input_tokens":46,"total_output_tokens":47,"total_tokens":93,"grounding_tool_count":[{"type":"google_search","count":3}]}}}`)
	o := gemini.NewInteractionsStreamObserver(&schemas.BifrostPassthroughRequest{Method: "POST", Path: "/interactions"})
	resp := &schemas.BifrostPassthroughResponse{}
	for _, e := range [][]byte{created, completed} {
		if u := o.Observe(e); u != nil {
			resp.PassthroughUsage = u
		}
	}
	o.Finalize(resp)
	job := resp.ProviderJob
	if job == nil || job.Usage == nil || job.Usage.LLMUsage == nil || job.Usage.LLMUsage.ToolUsage == nil || job.Usage.LLMUsage.ToolUsage.WebSearch == nil {
		t.Fatalf("job=%+v, want a finished run with web search usage", job)
	}
	if n := job.Usage.LLMUsage.ToolUsage.WebSearch.NumRequests; n != 3 {
		t.Fatalf("search units = %d, want 3 for a Gemini 3 run", n)
	}
}

// TestInteractionsStreamObserverKeepsSearchCount pins that a stream whose events name no model hands its
// search count to settlement, which counts them by the model the create named. A stream that names its
// model has them in its usage already.
func TestInteractionsStreamObserverKeepsSearchCount(t *testing.T) {
	const usage = `"usage":{"total_input_tokens":46,"total_output_tokens":47,"total_tokens":93,"grounding_tool_count":[{"type":"google_search","count":3}]}`
	for model, want := range map[string]int{"": 3, `"model":"gemini-3-flash-preview",`: 0} {
		o := gemini.NewInteractionsStreamObserver(&schemas.BifrostPassthroughRequest{Method: "POST", Path: "/interactions"})
		resp := &schemas.BifrostPassthroughResponse{}
		o.Observe([]byte(`{"event_type":"interaction.created","interaction":{"id":"int_s",` + model + `"status":"in_progress"}}`))
		o.Observe([]byte(`{"event_type":"interaction.completed","interaction":{"id":"int_s","status":"completed",` + usage + `}}`))
		o.Finalize(resp)
		if resp.ProviderJob == nil {
			t.Fatalf("model %q: no job", model)
		}
		if got := resp.ProviderJob.SearchQueries; got != want {
			t.Errorf("model %q: SearchQueries = %d, want %d", model, got, want)
		}
	}
}

// TestInteractionsStreamObserverModelAfterUsage pins that searches counted before the stream named its model
// are priced with that model, whichever event comes first.
func TestInteractionsStreamObserverModelAfterUsage(t *testing.T) {
	const usage = `{"event_type":"interaction.completed","interaction":{"id":"int_s","status":"completed","usage":{"total_input_tokens":46,"total_output_tokens":47,"total_tokens":93,"grounding_tool_count":[{"type":"google_search","count":3}]}}}`
	named := func(model string) string {
		return `{"event_type":"interaction.status_update","interaction_id":"int_s","interaction":{"id":"int_s","model":"` + model + `","status":"completed"}}`
	}
	for model, want := range map[string]int{"gemini-3-flash-preview": 3, "gemini-2.5-flash": 1} {
		for _, events := range [][]string{{usage, named(model)}, {named(model), usage}} {
			o := gemini.NewInteractionsStreamObserver(&schemas.BifrostPassthroughRequest{Method: "POST", Path: "/interactions"})
			resp := &schemas.BifrostPassthroughResponse{}
			for _, e := range events {
				o.Observe([]byte(e))
			}
			o.Finalize(resp)
			job := resp.ProviderJob
			if job == nil || job.Usage == nil || job.Usage.LLMUsage.ToolUsage == nil {
				t.Fatalf("%s: job=%+v", model, job)
			}
			if n := job.Usage.LLMUsage.ToolUsage.WebSearch.NumRequests; n != want || *job.Usage.LLMUsage.CompletionTokensDetails.NumSearchQueries != want || job.SearchQueries != 0 {
				t.Errorf("%s: units=%d left=%d, want %d and 0", model, n, job.SearchQueries, want)
			}
		}
	}
}

// TestExtractGeminiVeoUsageCountsEveryRequestedVideo: a Veo request reports
// the duration times the number of videos it asks for, on the Gemini and the
// Vertex path, with an invalid count read as one video.
func TestExtractGeminiVeoUsageCountsEveryRequestedVideo(t *testing.T) {
	paths := map[string]string{
		"gemini": "/v1beta/models/veo-3.1-generate-preview:predictLongRunning",
		"vertex": "/v1/projects/p/locations/us-central1/publishers/google/models/veo-3.0-generate-001:predictLongRunning",
	}
	for route, path := range paths {
		for _, tc := range []struct {
			name, body string
			want       int
		}{
			{name: "sampleCount", body: `{"parameters":{"durationSeconds":6,"sampleCount":4}}`, want: 24},
			{name: "numberOfVideos", body: `{"parameters":{"durationSeconds":5,"numberOfVideos":2}}`, want: 10},
			{name: "sampleCount wins over numberOfVideos", body: `{"parameters":{"durationSeconds":8,"sampleCount":3,"numberOfVideos":2}}`, want: 24},
			{name: "default duration with a count", body: `{"parameters":{"sampleCount":2}}`, want: 16},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				u := gemini.ExtractGeminiPassthroughUsage(path, []byte(tc.body), []byte(`{"name":"operations/abc"}`))
				if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != tc.want {
					t.Fatalf("video seconds = %+v, want %d", u, tc.want)
				}
			})
		}
	}
}

// TestExtractGeminiVeoUsageOneVideoByDefault: a request that asks for one
// video, or names no count, reports the duration once.
func TestExtractGeminiVeoUsageOneVideoByDefault(t *testing.T) {
	path := "/v1beta/models/veo-3.1-generate-preview:predictLongRunning"
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{name: "no count", body: `{"parameters":{"durationSeconds":6}}`, want: 6},
		{name: "count of one", body: `{"parameters":{"durationSeconds":6,"sampleCount":1}}`, want: 6},
		{name: "count of one written as a float", body: `{"parameters":{"durationSeconds":6,"sampleCount":1.0}}`, want: 6},
		{name: "no parameters", body: `{"instances":[{"prompt":"a cat"}]}`, want: 8},
		{name: "null count", body: `{"parameters":{"durationSeconds":6,"sampleCount":null}}`, want: 6},
		{name: "null on both names", body: `{"parameters":{"durationSeconds":6,"sampleCount":null,"numberOfVideos":null}}`, want: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := gemini.ExtractGeminiPassthroughUsage(path, []byte(tc.body), nil)
			if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != tc.want {
				t.Fatalf("video seconds = %+v, want %d", u, tc.want)
			}
		})
	}
}

// TestExtractGeminiVeoUsageReadsTheCountAsANumber: a count is read as the
// number the upstream reads (a protobuf Value, where a JSON number is a
// double), so a whole value counts that many videos however it is written, a
// digit-only string too, and a count that cannot be read as a positive whole
// number counts the most one request can generate (4), never one.
func TestExtractGeminiVeoUsageReadsTheCountAsANumber(t *testing.T) {
	path := "/v1beta/models/veo-3.1-generate-preview:predictLongRunning"
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{name: "zero fraction", body: `{"parameters":{"durationSeconds":8,"sampleCount":4.0}}`, want: 32},
		{name: "exponent", body: `{"parameters":{"durationSeconds":8,"sampleCount":4e0}}`, want: 32},
		{name: "exponent with a fraction", body: `{"parameters":{"durationSeconds":8,"sampleCount":0.3e1}}`, want: 24},
		{name: "digit string", body: `{"parameters":{"durationSeconds":8,"sampleCount":"4"}}`, want: 32},
		{name: "numberOfVideos as a float", body: `{"parameters":{"durationSeconds":5,"numberOfVideos":2.0}}`, want: 10},
		{name: "fraction past float precision", body: `{"parameters":{"durationSeconds":6,"sampleCount":2.0000000000000001}}`, want: 12},
		{name: "fraction", body: `{"parameters":{"durationSeconds":6,"sampleCount":2.5}}`, want: 24},
		{name: "zero", body: `{"parameters":{"durationSeconds":6,"sampleCount":0}}`, want: 24},
		{name: "negative", body: `{"parameters":{"durationSeconds":6,"sampleCount":-3}}`, want: 24},
		{name: "string that is not digits", body: `{"parameters":{"durationSeconds":6,"sampleCount":"four"}}`, want: 24},
		{name: "signed string", body: `{"parameters":{"durationSeconds":6,"sampleCount":"+4"}}`, want: 24},
		{name: "boolean", body: `{"parameters":{"durationSeconds":6,"sampleCount":true}}`, want: 24},
		{name: "object", body: `{"parameters":{"durationSeconds":6,"sampleCount":{"n":2}}}`, want: 24},
		{name: "past int64", body: `{"parameters":{"durationSeconds":6,"sampleCount":99999999999999999999}}`, want: 24},
		{name: "product past int64", body: `{"parameters":{"durationSeconds":6,"sampleCount":9223372036854775807}}`, want: 24},
		{name: "unreadable sampleCount still wins over numberOfVideos", body: `{"parameters":{"durationSeconds":6,"sampleCount":"x","numberOfVideos":1}}`, want: 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := gemini.ExtractGeminiPassthroughUsage(path, []byte(tc.body), nil)
			if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != tc.want {
				t.Fatalf("video seconds = %+v, want %d", u, tc.want)
			}
		})
	}
}

// TestExtractGeminiVeoUsageTakesTheLargestOfDuplicateKeys: JSON parsers
// disagree on which of a duplicated key wins, so the largest duplicate of the
// count, of the duration and of the parameters object is used, never less
// than the upstream could read.
func TestExtractGeminiVeoUsageTakesTheLargestOfDuplicateKeys(t *testing.T) {
	path := "/v1/projects/p/locations/us-central1/publishers/google/models/veo-3.0-generate-001:predictLongRunning"
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{name: "count, larger last", body: `{"parameters":{"durationSeconds":8,"sampleCount":1,"sampleCount":4}}`, want: 32},
		{name: "count, larger first", body: `{"parameters":{"durationSeconds":8,"sampleCount":4,"sampleCount":1}}`, want: 32},
		{name: "numberOfVideos", body: `{"parameters":{"durationSeconds":5,"numberOfVideos":1,"numberOfVideos":3}}`, want: 15},
		{name: "duration", body: `{"parameters":{"durationSeconds":4,"sampleCount":2,"durationSeconds":8}}`, want: 16},
		{name: "parameters object", body: `{"parameters":{"durationSeconds":4,"sampleCount":1},"parameters":{"durationSeconds":8,"sampleCount":3}}`, want: 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := gemini.ExtractGeminiPassthroughUsage(path, []byte(tc.body), nil)
			if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != tc.want {
				t.Fatalf("video seconds = %+v, want %d", u, tc.want)
			}
		})
	}
}

// BenchmarkExtractGeminiVeoUsage measures the usage read of a Veo request
// whose count is a plain integer, the common shape.
func BenchmarkExtractGeminiVeoUsage(b *testing.B) {
	path := "/v1beta/models/veo-3.1-generate-preview:predictLongRunning"
	body := []byte(`{"instances":[{"prompt":"a cat walking on a beach at sunset"}],"parameters":{"aspectRatio":"16:9","durationSeconds":8,"sampleCount":2}}`)
	b.ReportAllocs()
	for b.Loop() {
		if u := gemini.ExtractGeminiPassthroughUsage(path, body, nil); u == nil {
			b.Fatal("no usage")
		}
	}
}

// TestExtractGeminiVeoUsageBoundsTheCountToTheProviderRange: one Veo request
// generates at most four videos, so a count above four counts four however it is
// written, also when a duplicate of it is in range.
func TestExtractGeminiVeoUsageBoundsTheCountToTheProviderRange(t *testing.T) {
	path := "/v1beta/models/veo-3.1-generate-preview:predictLongRunning"
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{name: "integer", body: `{"parameters":{"durationSeconds":2,"sampleCount":3000000000}}`, want: 8},
		{name: "five", body: `{"parameters":{"durationSeconds":8,"sampleCount":5}}`, want: 32},
		{name: "digit string", body: `{"parameters":{"durationSeconds":8,"sampleCount":"100"}}`, want: 32},
		{name: "exponent", body: `{"parameters":{"durationSeconds":8,"sampleCount":1e3}}`, want: 32},
		{name: "numberOfVideos", body: `{"parameters":{"durationSeconds":5,"numberOfVideos":50}}`, want: 20},
		{name: "duplicate, one in range and one above", body: `{"parameters":{"durationSeconds":8,"sampleCount":2,"sampleCount":40}}`, want: 32},
		{name: "duplicate, one above and one in range", body: `{"parameters":{"durationSeconds":8,"sampleCount":40,"sampleCount":2}}`, want: 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := gemini.ExtractGeminiPassthroughUsage(path, []byte(tc.body), nil)
			if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != tc.want {
				t.Fatalf("video seconds = %+v, want %d", u, tc.want)
			}
		})
	}
}

// TestExtractGeminiVeoUsageUsesTheLargerOfBothCountNames: a request that names
// both sampleCount and numberOfVideos is counted at the larger of the two, and a
// null count is not set, so the other name or the default of one applies.
func TestExtractGeminiVeoUsageUsesTheLargerOfBothCountNames(t *testing.T) {
	path := "/v1beta/models/veo-3.1-generate-preview:predictLongRunning"
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{name: "numberOfVideos larger", body: `{"parameters":{"durationSeconds":8,"sampleCount":1,"numberOfVideos":4}}`, want: 32},
		{name: "sampleCount larger", body: `{"parameters":{"durationSeconds":8,"sampleCount":3,"numberOfVideos":2}}`, want: 24},
		{name: "null sampleCount", body: `{"parameters":{"durationSeconds":8,"sampleCount":null,"numberOfVideos":2}}`, want: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := gemini.ExtractGeminiPassthroughUsage(path, []byte(tc.body), nil)
			if u == nil || u.VideoSeconds == nil || *u.VideoSeconds != tc.want {
				t.Fatalf("video seconds = %+v, want %d", u, tc.want)
			}
		})
	}
}
