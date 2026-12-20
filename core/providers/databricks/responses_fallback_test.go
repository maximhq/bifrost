package databricks_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/databricks"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

const stubResponsesResponse = `{
	"id": "resp-1",
	"object": "response",
	"created_at": 1700000000,
	"model": "m",
	"status": "completed",
	"output": [{"type": "message", "id": "msg-1", "status": "completed", "role": "assistant", "content": [{"type": "output_text", "text": "ok", "annotations": []}]}],
	"usage": {"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}
}`

const stubResponsesStream = "event: response.created\n" +
	`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp-1","object":"response","created_at":1,"model":"m","status":"in_progress"}}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","sequence_number":1,"response":{"id":"resp-1","object":"response","created_at":1,"model":"m","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n"

const stubChatStream = `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}` + "\n\n" +
	`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}` + "\n\n" +
	"data: [DONE]\n\n"

const passthroughUnsupportedBody = `{"error":{"message":"Responses API passthrough is not supported for model databricks-meta-llama-3-3-70b-instruct.","type":"invalid_request_error"}}`

// pathRecorder is a stub workspace that answers both native Responses routes
// (/serving-endpoints/responses and the AI Gateway's /ai-gateway/openai/v1/responses) according
// to responsesStatus and serves chat completions on both surfaces normally, remembering every
// path and body it was asked for.
type pathRecorder struct {
	mu              sync.Mutex
	paths           []string
	bodies          [][]byte
	responsesStatus int
	responsesBody   string
}

func (p *pathRecorder) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		p.mu.Lock()
		p.paths = append(p.paths, r.URL.Path)
		p.bodies = append(p.bodies, body)
		p.mu.Unlock()

		stream := r.URL.Query().Get("stream") == "true" || r.Header.Get("Accept") == "text/event-stream"
		switch r.URL.Path {
		case "/serving-endpoints/responses", "/ai-gateway/openai/v1/responses":
			if p.responsesStatus != http.StatusOK {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(p.responsesStatus)
				_, _ = w.Write([]byte(p.responsesBody))
				return
			}
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(stubResponsesStream))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(stubResponsesResponse))
		case "/serving-endpoints/chat/completions", "/ai-gateway/mlflow/v1/chat/completions":
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(stubChatStream))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(stubChatResponse))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func (p *pathRecorder) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.paths...)
}

func (p *pathRecorder) lastBody() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.bodies) == 0 {
		return nil
	}
	return p.bodies[len(p.bodies)-1]
}

func responsesRequest(model string) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Databricks,
		Model:    model,
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
}

func equalPaths(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestDatabricksResponsesFallsBackWhenPassthroughUnsupported reproduces the live failure:
// pay-per-token endpoints answer /serving-endpoints/responses with a 400 saying the surface
// is not supported. The request must then be served through chat completions, and once an
// endpoint has declined, later requests for the same model skip the failing round trip.
func TestDatabricksResponsesFallsBackWhenPassthroughUnsupported(t *testing.T) {
	t.Parallel()

	recorder := &pathRecorder{responsesStatus: http.StatusBadRequest, responsesBody: passthroughUnsupportedBody}
	provider, server := newStubProvider(t, recorder.handler(t))
	key := schemas.Key{
		Models: []string{"*"},
		Value:  *schemas.NewSecretVar("dapi-test"),
		DatabricksKeyConfig: &schemas.DatabricksKeyConfig{
			WorkspaceURL: *schemas.NewSecretVar(serverHost(t, server)),
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	response, bErr := provider.Responses(ctx, key, responsesRequest("databricks-meta-llama-3-3-70b-instruct"))
	if bErr != nil {
		t.Fatalf("Responses returned an error: %v", bErr)
	}
	if response == nil || len(response.Output) == 0 {
		t.Fatalf("Responses returned no output through the chat fallback: %#v", response)
	}
	want := []string{"/serving-endpoints/responses", "/serving-endpoints/chat/completions"}
	if got := recorder.seen(); !equalPaths(got, want) {
		t.Fatalf("first request paths: got %v, want %v", got, want)
	}

	if _, bErr := provider.Responses(ctx, key, responsesRequest("databricks-meta-llama-3-3-70b-instruct")); bErr != nil {
		t.Fatalf("second Responses returned an error: %v", bErr)
	}
	want = append(want, "/serving-endpoints/chat/completions")
	if got := recorder.seen(); !equalPaths(got, want) {
		t.Errorf("second request must skip the native route: got %v, want %v", got, want)
	}

	// The decision is per model: another endpoint on the same workspace still gets a try.
	if _, bErr := provider.Responses(ctx, key, responsesRequest("databricks-gpt-oss-120b")); bErr != nil {
		t.Fatalf("Responses for a second model returned an error: %v", bErr)
	}
	want = append(want, "/serving-endpoints/responses", "/serving-endpoints/chat/completions")
	if got := recorder.seen(); !equalPaths(got, want) {
		t.Errorf("a different model must try the native route: got %v, want %v", got, want)
	}
}

// TestDatabricksResponsesStreamFallsBackWhenPassthroughUnsupported covers the streaming
// path, where the 400 arrives before any chunk so retrying through chat loses nothing.
func TestDatabricksResponsesStreamFallsBackWhenPassthroughUnsupported(t *testing.T) {
	t.Parallel()

	recorder := &pathRecorder{responsesStatus: http.StatusBadRequest, responsesBody: passthroughUnsupportedBody}
	provider, server := newStubProvider(t, recorder.handler(t))
	key := schemas.Key{
		Models: []string{"*"},
		Value:  *schemas.NewSecretVar("dapi-test"),
		DatabricksKeyConfig: &schemas.DatabricksKeyConfig{
			WorkspaceURL: *schemas.NewSecretVar(serverHost(t, server)),
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stream, bErr := provider.ResponsesStream(ctx, noopPostHook, nil, key, responsesRequest("databricks-meta-llama-3-3-70b-instruct"))
	if bErr != nil {
		t.Fatalf("ResponsesStream returned an error: %v", bErr)
	}
	chunks := 0
	for range stream {
		chunks++
	}
	if chunks == 0 {
		t.Fatal("ResponsesStream produced no chunks through the chat fallback")
	}
	want := []string{"/serving-endpoints/responses", "/serving-endpoints/chat/completions"}
	if got := recorder.seen(); !equalPaths(got, want) {
		t.Fatalf("paths: got %v, want %v", got, want)
	}

	stream, bErr = provider.ResponsesStream(ctx, noopPostHook, nil, key, responsesRequest("databricks-meta-llama-3-3-70b-instruct"))
	if bErr != nil {
		t.Fatalf("second ResponsesStream returned an error: %v", bErr)
	}
	for range stream {
	}
	want = append(want, "/serving-endpoints/chat/completions")
	if got := recorder.seen(); !equalPaths(got, want) {
		t.Errorf("second stream must skip the native route: got %v, want %v", got, want)
	}
}

// TestDatabricksResponsesStaysNativeWhenSupported pins that an endpoint which does serve the
// Responses API is not needlessly emulated.
func TestDatabricksResponsesStaysNativeWhenSupported(t *testing.T) {
	t.Parallel()

	recorder := &pathRecorder{responsesStatus: http.StatusOK}
	provider, server := newStubProvider(t, recorder.handler(t))
	key := schemas.Key{
		Models: []string{"*"},
		Value:  *schemas.NewSecretVar("dapi-test"),
		DatabricksKeyConfig: &schemas.DatabricksKeyConfig{
			WorkspaceURL: *schemas.NewSecretVar(serverHost(t, server)),
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, bErr := provider.Responses(ctx, key, responsesRequest("databricks-meta-llama-3-3-70b-instruct")); bErr != nil {
		t.Fatalf("Responses returned an error: %v", bErr)
	}
	if _, bErr := provider.Responses(ctx, key, responsesRequest("databricks-meta-llama-3-3-70b-instruct")); bErr != nil {
		t.Fatalf("second Responses returned an error: %v", bErr)
	}
	want := []string{"/serving-endpoints/responses", "/serving-endpoints/responses"}
	if got := recorder.seen(); !equalPaths(got, want) {
		t.Errorf("paths: got %v, want %v", got, want)
	}
}

// TestDatabricksResponsesOtherErrorsAreNotRetried pins that only the "surface not
// supported" rejection triggers emulation. Any other 400 is the caller's request being
// wrong, and replaying it through chat would only hide the real message.
func TestDatabricksResponsesOtherErrorsAreNotRetried(t *testing.T) {
	t.Parallel()

	recorder := &pathRecorder{
		responsesStatus: http.StatusBadRequest,
		responsesBody:   `{"error":{"message":"max_output_tokens must be positive","type":"invalid_request_error"}}`,
	}
	provider, server := newStubProvider(t, recorder.handler(t))
	key := schemas.Key{
		Models: []string{"*"},
		Value:  *schemas.NewSecretVar("dapi-test"),
		DatabricksKeyConfig: &schemas.DatabricksKeyConfig{
			WorkspaceURL: *schemas.NewSecretVar(serverHost(t, server)),
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, bErr := provider.Responses(ctx, key, responsesRequest("databricks-meta-llama-3-3-70b-instruct"))
	if bErr == nil {
		t.Fatal("Responses succeeded, want the upstream 400 surfaced")
	}
	if bErr.Error == nil || bErr.Error.Message != "max_output_tokens must be positive" {
		t.Errorf("error message: got %#v, want the upstream message", bErr.Error)
	}
	want := []string{"/serving-endpoints/responses"}
	if got := recorder.seen(); !equalPaths(got, want) {
		t.Errorf("paths: got %v, want %v (no chat retry)", got, want)
	}
}

func noopPostHook(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

// newRecorderWorkspace returns a provider and key pointed at recorder.
func newRecorderWorkspace(t *testing.T, recorder *pathRecorder) (*databricks.DatabricksProvider, schemas.Key) {
	t.Helper()
	provider, server := newStubProvider(t, recorder.handler(t))
	return provider, schemas.Key{
		Models:              []string{"*"},
		Value:               *schemas.NewSecretVar("dapi-test"),
		DatabricksKeyConfig: &schemas.DatabricksKeyConfig{WorkspaceURL: *schemas.NewSecretVar(serverHost(t, server))},
	}
}

// runResponses sends a Responses request, unary or streamed, and drains any stream.
func runResponses(provider *databricks.DatabricksProvider, key schemas.Key, request *schemas.BifrostResponsesRequest, stream bool) *schemas.BifrostError {
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !stream {
		_, bErr := provider.Responses(ctx, key, request)
		return bErr
	}
	ch, bErr := provider.ResponsesStream(ctx, noopPostHook, nil, key, request)
	if bErr != nil {
		return bErr
	}
	var first *schemas.BifrostError
	for chunk := range ch {
		if chunk != nil && chunk.BifrostError != nil && first == nil {
			first = chunk.BifrostError
		}
	}
	return first
}

// TestDatabricksGPTResponsesUseOpenAIRoute pins where a Responses request goes on the AI Gateway:
// OpenAI models take the gateway's OpenAI Responses route natively, with the wire model name;
// every other model is still emulated through chat completions, since the MLflow surface has no
// Responses route; Model Serving keeps /serving-endpoints/responses.
func TestDatabricksGPTResponsesUseOpenAIRoute(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, model, wantPath, wantModel string
	}{
		{"gpt short name on the ai gateway", "gpt-5-5", "/ai-gateway/openai/v1/responses", "system.ai.gpt-5-5"},
		{"gpt catalog name on the ai gateway", "system.ai.gpt-6-2-sol", "/ai-gateway/openai/v1/responses", "system.ai.gpt-6-2-sol"},
		{"gpt on model serving", "databricks-gpt-5-5", "/serving-endpoints/responses", "databricks-gpt-5-5"},
		{"an open model on the ai gateway is emulated", "system.ai.llama-4-maverick", "/ai-gateway/mlflow/v1/chat/completions", "system.ai.llama-4-maverick"},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			name := tt.name
			if stream {
				name += "/stream"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				recorder := &pathRecorder{responsesStatus: http.StatusOK}
				provider, key := newRecorderWorkspace(t, recorder)
				if bErr := runResponses(provider, key, responsesRequest(tt.model), stream); bErr != nil {
					t.Fatalf("request failed: %v", bErr.Error)
				}
				if got := recorder.seen(); !equalPaths(got, []string{tt.wantPath}) {
					t.Fatalf("paths: got %v, want [%s]", got, tt.wantPath)
				}
				if got := gjson.GetBytes(recorder.lastBody(), "model").String(); got != tt.wantModel {
					t.Errorf("model on the wire: got %q, want %q", got, tt.wantModel)
				}
			})
		}
	}
}

// TestDatabricksResponsesDropsStatefulFields pins the fields Databricks' OpenAI Responses
// passthrough rejects with a 400 on both surfaces (store=true, background, previous_response_id,
// the code_interpreter tool). They are dropped rather than failing the request; store=false and
// other tools go through.
func TestDatabricksResponsesDropsStatefulFields(t *testing.T) {
	t.Parallel()

	for _, model := range []string{"system.ai.gpt-5-5", "databricks-gpt-5-5"} {
		t.Run(model, func(t *testing.T) {
			t.Parallel()
			recorder := &pathRecorder{responsesStatus: http.StatusOK}
			provider, key := newRecorderWorkspace(t, recorder)
			request := responsesRequest(model)
			request.Params = &schemas.ResponsesParameters{
				Store:              new(true),
				Background:         new(true),
				PreviousResponseID: new("resp_abc123"),
				Tools: []schemas.ResponsesTool{
					{Type: schemas.ResponsesToolTypeCodeInterpreter},
					{Type: schemas.ResponsesToolTypeWebSearch},
				},
			}
			snapshot := marshalParams(t, request.Params)
			if bErr := runResponses(provider, key, request, false); bErr != nil {
				t.Fatalf("request failed: %v", bErr.Error)
			}
			body := recorder.lastBody()
			for _, field := range []string{"store", "background", "previous_response_id"} {
				if gjson.GetBytes(body, field).Exists() {
					t.Errorf("%s reached Databricks: %s", field, body)
				}
			}
			if types := gjson.GetBytes(body, "tools.#.type").String(); strings.Contains(types, "code_interpreter") || !strings.Contains(types, "web_search") {
				t.Errorf("tools on the wire: %s", types)
			}
			if after := marshalParams(t, request.Params); after != snapshot {
				t.Errorf("sanitizing the wire request mutated the caller's request:\nbefore %s\nafter  %s", snapshot, after)
			}

			// store=false goes through alone and next to each dropped field.
			for _, params := range []*schemas.ResponsesParameters{
				{Store: new(false)},
				{Store: new(false), Background: new(true)},
				{Store: new(false), BackgroundOptions: &schemas.ResponsesBackgroundOptions{CompletionWindow: new("2h")}},
				{Store: new(false), PreviousResponseID: new("resp_abc123")},
			} {
				request.Params = params
				snapshot := marshalParams(t, params)
				if bErr := runResponses(provider, key, request, false); bErr != nil {
					t.Fatalf("request failed: %v", bErr.Error)
				}
				body := recorder.lastBody()
				if got := gjson.GetBytes(body, "store"); !got.Exists() || got.Bool() {
					t.Errorf("store=false must reach Databricks: %s", body)
				}
				if after := marshalParams(t, params); after != snapshot {
					t.Errorf("sanitizing the wire request mutated the caller's request:\nbefore %s\nafter  %s", snapshot, after)
				}
				for _, field := range []string{"background", "background_options", "previous_response_id"} {
					if gjson.GetBytes(body, field).Exists() {
						t.Errorf("%s reached Databricks: %s", field, body)
					}
				}
			}
		})
	}
}

// marshalParams snapshots every parameter value, pointers and tool contents included, so a
// comparison after the call catches any in-place change to the caller's request.
func marshalParams(t *testing.T, params *schemas.ResponsesParameters) string {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return string(raw)
}

// TestDatabricksGPTResponsesFallBackOnTheAIGateway covers an OpenAI-named model the OpenAI route
// does not serve (gpt-oss answers "Responses API passthrough is not supported"): the request is
// emulated through chat and later requests for that model skip the OpenAI route.
func TestDatabricksGPTResponsesFallBackOnTheAIGateway(t *testing.T) {
	t.Parallel()

	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "unary", true: "stream"}[stream], func(t *testing.T) {
			t.Parallel()
			recorder := &pathRecorder{responsesStatus: http.StatusBadRequest, responsesBody: passthroughUnsupportedBody}
			provider, key := newRecorderWorkspace(t, recorder)
			const native, chat = "/ai-gateway/openai/v1/responses", "/ai-gateway/mlflow/v1/chat/completions"
			if bErr := runResponses(provider, key, responsesRequest("system.ai.gpt-oss-120b"), stream); bErr != nil {
				t.Fatalf("first request failed: %v", bErr.Error)
			}
			if bErr := runResponses(provider, key, responsesRequest("system.ai.gpt-oss-120b"), stream); bErr != nil {
				t.Fatalf("second request failed: %v", bErr.Error)
			}
			if got, want := recorder.seen(), []string{native, chat, chat}; !equalPaths(got, want) {
				t.Errorf("paths: got %v, want %v", got, want)
			}
		})
	}
}
