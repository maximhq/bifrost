package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/integrations"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

type loginDecodeConfigStore struct {
	configstore.ConfigStore
}

func TestDecisionRoutesPreserveSystemOneOrder(t *testing.T) {
	captured := make(chan []byte, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected upstream request: %s %s, read error %v", r.Method, r.URL.Path, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		captured <- body
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"jev-latest","answers":{"z_step":{"type":"choice","choice":"proceed"},"a_confirm":{"type":"noul","noul":0.9}}}`)
	}))
	defer upstream.Close()
	network := schemas.DefaultNetworkConfig
	network.BaseURL, network.AllowPrivateNetwork = upstream.URL, true
	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.Typesafe: {NetworkConfig: &network},
	}, map[schemas.ModelProvider][]schemas.Key{
		schemas.Typesafe: {{Value: *schemas.NewSecretVar("test-key"), Models: schemas.WhiteList{"*"}, Weight: 1}},
	})
	clientSettings := *cfg.ClientSettings()
	clientSettings.AllowPerRequestRawOverride = true
	libtest.WithSettings(t, cfg, libtest.Settings{Client: &clientSettings})
	logger := bifrost.NewNoOpLogger()
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{Account: lib.NewBaseAccount(cfg), Logger: logger})
	require.NoError(t, err)
	defer client.Shutdown()
	handler, err := NewInferenceHandler(nil, client, cfg)
	require.NoError(t, err)
	routes := router.New()
	handler.RegisterRoutes(routes)
	integrations.NewTypesafeRouter(client, cfg, nil, logger).RegisterRoutes(routes)

	const state = `{ "zulu": { "z_nested": 9007199254740993, "a_nested": 2 }, "alpha": "turn  3" }`
	const compactState = `{"zulu":{"z_nested":9007199254740993,"a_nested":2},"alpha":"turn  3"}`
	const nativeQuestions = `{"z_step":{"type":"choice","criteria":{"proceed":"first","change_same_topic":"same","change_new_topic":null}},"a_confirm":{"type":"noul"}}`
	const unifiedQuestions = `[{"type":"choice","name":"z_step","choices":[{"value":"proceed","description":"first"},{"value":"change_same_topic","description":"same"},{"value":"change_new_topic"}]},{"type":"predicate","name":"a_confirm"}]`
	for _, tc := range []struct{ name, path, body string }{
		{"native", "/typesafe/v1/systemone", `{"model":"typesafe/jev-latest","state":` + state + `,"questions":` + nativeQuestions + `}`},
		{"unified", "/v1/decisions", `{"model":"typesafe/jev-latest","input":` + state + `,"questions":` + unifiedQuestions + `}`},
		{"legacy", "/v1/decisions", `{"model":"typesafe/jev-latest","state":` + state + `,"questions":` + strings.ReplaceAll(nativeQuestions, `"type":`, `"kind":`) + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			ctx.Request.SetRequestURI(tc.path)
			ctx.Request.Header.SetMethod(http.MethodPost)
			ctx.Request.Header.SetContentType("application/json")
			ctx.Request.Header.Set("x-bf-send-back-raw-request", "true")
			ctx.Request.SetBodyString(tc.body)
			routes.Handler(&ctx)
			require.Equal(t, http.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

			select {
			case body := <-captured:
				assert.Equal(t, compactState, gjson.GetBytes(body, "state").Raw)
				assert.Equal(t, nativeQuestions, gjson.GetBytes(body, "questions").Raw)
			default:
				t.Fatal("upstream did not receive the request")
			}
			if tc.name != "native" {
				wire := gjson.GetBytes(ctx.Response.Body(), "extra_fields.raw_request")
				assert.Equal(t, compactState, wire.Get("state").Raw)
				assert.Equal(t, nativeQuestions, wire.Get("questions").Raw)
			}
		})
	}
}

func TestSessionLoginInvalidPayloadDoesNotExposeDecoderDetails(t *testing.T) {
	h := &SessionHandler{configStore: &loginDecodeConfigStore{}}
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"username":1234,"password":"Suresh"}`)

	h.login(ctx)

	body := string(ctx.Response.Body())
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", ctx.Response.StatusCode(), fasthttp.StatusBadRequest, body)
	}
	if !strings.Contains(body, "Invalid request payload") {
		t.Fatalf("body = %s, want generic invalid payload message", body)
	}
	if strings.Contains(body, "cannot unmarshal") || strings.Contains(body, "username") || strings.Contains(body, "Go struct field") {
		t.Fatalf("body exposes decoder internals: %s", body)
	}
}

func TestPrepareRequestInvalidPayloadDoesNotExposeDecoderDetails(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"model":1234,"prompt":"hello"}`)

	_, _, err := prepareRequest[TextRequest](ctx, nil, nil)
	if err == nil {
		t.Fatal("expected error for invalid payload")
	}
	msg := err.Error()
	if msg != "Invalid request payload" {
		t.Fatalf("error = %q, want generic invalid payload message", msg)
	}
	if strings.Contains(msg, "cannot unmarshal") || strings.Contains(msg, "model") || strings.Contains(msg, "Go struct field") {
		t.Fatalf("error exposes decoder internals: %s", msg)
	}
}

// decodeRequest exercises the production prepareRequest path without extracting extras.
func decodeRequest[T baseRequest](t *testing.T, body []byte) *T {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody(body)
	req, _, err := prepareRequest[T](ctx, nil, nil)
	if err != nil {
		t.Fatalf("prepareRequest: %v", err)
	}
	return req
}

// TestResponsesRequestDecodeAllSections guards the plain-struct decoding of
// ResponsesRequest: Go promotes UnmarshalJSON from embedded types, so
// if ResponsesParameters ever gains a custom UnmarshalJSON, sonic would call
// the promoted method and silently drop Input and BifrostParams. This test
// fails loudly if that happens. (ChatRequest hit exactly this: ChatParameters
// has a custom unmarshaller, hence ChatRequest keeps its explicit one.)
func TestResponsesRequestDecodeAllSections(t *testing.T) {
	body := []byte(`{
		"model": "openai/gpt-4o",
		"stream": true,
		"fallbacks": ["anthropic/claude-sonnet-5"],
		"input": [{"role": "user", "content": "hello"}],
		"temperature": 0.5,
		"max_output_tokens": 128
	}`)
	req := decodeRequest[ResponsesRequest](t, body)

	if req.Model != "openai/gpt-4o" {
		t.Errorf("BifrostParams.Model lost: got %q", req.Model)
	}
	if req.Stream == nil || !*req.Stream {
		t.Errorf("BifrostParams.Stream lost")
	}
	if len(req.Fallbacks) != 1 {
		t.Errorf("BifrostParams.Fallbacks lost: got %v", req.Fallbacks)
	}
	if len(req.Input.ResponsesRequestInputArray) != 1 {
		t.Fatalf("Input lost: got %d messages", len(req.Input.ResponsesRequestInputArray))
	}
	if req.Temperature == nil || *req.Temperature != 0.5 {
		t.Errorf("ResponsesParameters.Temperature lost")
	}
	if req.MaxOutputTokens == nil || *req.MaxOutputTokens != 128 {
		t.Errorf("ResponsesParameters.MaxOutputTokens lost")
	}
}

// TestResponsesRequestParamsNonNilWithoutParamFields pins the core request's
// non-nil Params invariant even when the body carries no parameter fields.
func TestResponsesRequestParamsNonNilWithoutParamFields(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"model":"openai/gpt-4o","input":"hi"}`)
	req, coreReq, err := prepareResponsesRequest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if coreReq.Params == nil {
		t.Fatal("Params is nil for a body without parameter fields")
	}
	if req.Input.ResponsesRequestInputStr == nil || *req.Input.ResponsesRequestInputStr != "hi" {
		t.Errorf("string-form input lost")
	}
}

// /v1/responses must carry prewarm and background_options as typed params: left to
// extra params they only reach the provider behind the passthrough header.
func TestPrepareResponsesRequestKeepsPrewarmAndBackgroundOptions(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"model":"openai/gpt-6.2-sol","input":"hi","background":true,` +
		`"background_options":{"completion_window":"2h","continuation_id":"run-1"},` +
		`"prompt_cache_options":{"prewarm":true,"comparison_response_id":"resp_1"}}`)
	_, coreReq, err := prepareResponsesRequest(ctx, nil)
	require.NoError(t, err)
	raw, err := sonic.MarshalString(coreReq.Params)
	require.NoError(t, err)
	assert.JSONEq(t, `{"completion_window":"2h","continuation_id":"run-1"}`, gjson.Get(raw, "background_options").Raw)
	assert.JSONEq(t, `{"prewarm":true,"comparison_response_id":"resp_1"}`, gjson.Get(raw, "prompt_cache_options").Raw)
	assert.NotContains(t, coreReq.Params.ExtraParams, "background_options", "typed field must not also ride in extra params")
}

func TestPrepareResponsesRequestNullClearsParameters(t *testing.T) {
	for _, tt := range []struct {
		field string
		value string
	}{
		{field: "temperature", value: `0.7`},
		{field: "max_output_tokens", value: `128`},
		{field: "instructions", value: `"previous instructions"`},
		{field: "metadata", value: `{"tag":"previous"}`},
		{field: "include", value: `["file_search_call.results"]`},
		{field: "tools", value: `[{"type":"function","name":"test_fn","parameters":{"type":"object","properties":{}}}]`},
		{field: "tool_choice", value: `"auto"`},
		{field: "reasoning", value: `{"effort":"low"}`},
		{field: "store", value: `true`},
		{field: "access_programs", value: `{"cyber":"standard"}`},
	} {
		for _, key := range []string{tt.field, strings.ToUpper(tt.field)} {
			t.Run(key, func(t *testing.T) {
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.SetBodyString(`{"model":"openai/gpt-4o","input":"hi","` + tt.field + `":` + tt.value + `,"` + key + `":null}`)
				_, req, err := prepareResponsesRequest(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				// Check both the internal parameters and the provider's typed
				// request, before ExtraParams can mask a stale parameter.
				for _, value := range []any{req.Params, openai.ToOpenAIResponsesRequest(nil, req)} {
					body, err := providerUtils.MarshalSorted(value)
					if err != nil {
						t.Fatal(err)
					}
					var fields map[string]json.RawMessage
					if err := json.Unmarshal(body, &fields); err != nil {
						t.Fatal(err)
					}
					if _, ok := fields[tt.field]; ok {
						t.Errorf("null must clear %s in %T: %s", tt.field, value, body)
					}
				}
			})
		}
	}
}

func TestPrepareResponsesRequestPreservesRawNull(t *testing.T) {
	for _, fields := range []string{
		`"context_management":null`,
		`"context_management":[],"context_management":null`,
		`"context_management":[],"CONTEXT_MANAGEMENT":null`,
		`"c\u006fntext_management":null`,
	} {
		t.Run(fields, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBodyString(`{"model":"openai/gpt-4o","input":"hi",` + fields + `}`)
			_, req, err := prepareResponsesRequest(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(req.Params.ContextManagement); got != "null" {
				t.Errorf("context_management = %q, want raw null", got)
			}
		})
	}
}

// TestChatRequestDecodeAllSections documents why ChatRequest keeps its custom
// UnmarshalJSON: ChatParameters has one, and dropping ChatRequest's would let
// the promoted method swallow Messages and BifrostParams.
func TestChatRequestDecodeAllSections(t *testing.T) {
	body := []byte(`{
		"model": "openai/gpt-4o",
		"stream": true,
		"messages": [{"role": "user", "content": "hi"}],
		"temperature": 0.5
	}`)
	req := decodeRequest[ChatRequest](t, body)

	if req.Model != "openai/gpt-4o" {
		t.Errorf("BifrostParams.Model lost: got %q", req.Model)
	}
	if len(req.Messages) != 1 {
		t.Errorf("Messages lost: got %d", len(req.Messages))
	}
	if req.ChatParameters == nil || req.Temperature == nil || *req.Temperature != 0.5 {
		t.Errorf("ChatParameters.Temperature lost")
	}
}

// nativeChatPreparationRoutes uses nil clients and a nil executor to catch dispatch or job submission.
var nativeChatPreparationRoutes = []struct {
	name   string
	stream bool
	handle fasthttp.RequestHandler
}{
	{"stream=false", false, (&CompletionHandler{}).chatCompletion},
	{"stream=true", true, (&CompletionHandler{}).chatCompletion},
	{"async", false, (&AsyncHandler{}).asyncChatCompletion},
}

// TestChatCompletionRequiresMessageRole verifies missing, null, and empty roles produce an indexed
// JSON 400 error for synchronous, streaming, and asynchronous submissions.
func TestChatCompletionRequiresMessageRole(t *testing.T) {
	for _, route := range nativeChatPreparationRoutes {
		for _, tc := range []struct {
			name, messages string
			index          int
		}{
			{"missing", `[{"content":"hello"}]`, 0},
			{"empty", `[{"role":"","content":"hello"}]`, 0},
			{"null", `[{"role":null,"content":"hello"}]`, 0},
			{"null message", `[null]`, 0},
			{"later message", `[{"role":"user","content":"hello"},{"content":"world"}]`, 1},
		} {
			t.Run(tc.name+"/"+route.name, func(t *testing.T) {
				var ctx fasthttp.RequestCtx
				ctx.Request.SetBodyString(fmt.Sprintf(`{"model":"ollama/gemma4:e4b","stream":%t,"messages":%s}`, route.stream, tc.messages))
				_, _, err := prepareChatCompletionRequest(&ctx, nil)
				require.EqualError(t, err, fmt.Sprintf("messages[%d].role is required", tc.index))
				route.handle(&ctx)
				require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
				require.Equal(t, "application/json", string(ctx.Response.Header.ContentType()))
				var response schemas.BifrostError
				require.NoError(t, json.Unmarshal(ctx.Response.Body(), &response))
				require.NotNil(t, response.Error)
				require.Equal(t, schemas.Ptr("invalid_request_error"), response.Error.Type)
				require.Equal(t, err.Error(), response.Error.Message)
			})
		}
	}
}

// TestChatCompletionPreservesPreparationErrorShape verifies non-role validation errors
// retain their existing JSON 400 response without an error.type field.
func TestChatCompletionPreservesPreparationErrorShape(t *testing.T) {
	for _, route := range nativeChatPreparationRoutes {
		for _, tc := range []struct {
			name, fields, message string
		}{
			{"empty messages", `,"messages":[]}`, "messages is required for chat completion"},
			{"missing messages", `}`, "messages is required for chat completion"},
			{"null messages", `,"messages":null}`, "messages is required for chat completion"},
			{"malformed JSON", `,"messages":[`, "Invalid request payload"},
			{"invalid messages type", `,"messages":42}`, "Invalid request payload"},
		} {
			t.Run(tc.name+"/"+route.name, func(t *testing.T) {
				var ctx fasthttp.RequestCtx
				ctx.Request.SetBodyString(fmt.Sprintf(`{"model":"openai/gpt-4o-mini","stream":%t%s`, route.stream, tc.fields))
				route.handle(&ctx)
				require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
				require.Equal(t, "application/json", string(ctx.Response.Header.ContentType()))
				var response struct {
					Error map[string]json.RawMessage `json:"error"`
				}
				require.NoError(t, json.Unmarshal(ctx.Response.Body(), &response))
				require.NotContains(t, response.Error, "type")
				var message string
				require.NoError(t, json.Unmarshal(response.Error["message"], &message))
				require.Equal(t, tc.message, message)
			})
		}
	}
}

// TestPrepareChatCompletionPreservesNonemptyRoles verifies standard and custom roles survive
// request preparation, including assistant messages containing only tool calls.
func TestPrepareChatCompletionPreservesNonemptyRoles(t *testing.T) {
	var ctx fasthttp.RequestCtx
	ctx.Request.SetBodyString(`{"model":"openai/gpt-4o-mini","messages":[{"role":"system","content":"be helpful"},{"role":"developer","content":"be brief"},{"role":"user","content":"hi"},{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"ok"},{"role":"custom","content":"provider extension"}]}`)
	req, converted, err := prepareChatCompletionRequest(&ctx, nil)
	require.NoError(t, err)
	require.Equal(t, req.Messages, converted.Input)
	for i, role := range []schemas.ChatMessageRole{"system", "developer", "user", "assistant", "tool", "custom"} {
		require.Equal(t, role, converted.Input[i].Role)
	}
}

// BenchmarkAsyncChatCompletionMissingRole measures preparation and the serialized async error.
func BenchmarkAsyncChatCompletionMissingRole(b *testing.B) {
	var h AsyncHandler
	var ctx fasthttp.RequestCtx
	ctx.Request.SetBodyString(`{"model":"openai/gpt-4o-mini","messages":[{"content":"hello"}]}`)
	h.asyncChatCompletion(&ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		b.Fatalf("expected a bad request, got %d", ctx.Response.StatusCode())
	}
	b.ReportAllocs()
	for b.Loop() {
		ctx.Response.Reset()
		h.asyncChatCompletion(&ctx)
	}
}

// BenchmarkPrepareChatCompletionRequest measures native chat decoding, validation, and conversion
// time and allocations as message counts grow, after warming the decoder.
func BenchmarkPrepareChatCompletionRequest(b *testing.B) {
	for _, count := range []int{1, 16, 128} {
		b.Run(fmt.Sprintf("messages=%d", count), func(b *testing.B) {
			message := `{"role":"user","content":"hello"}`
			body := `{"model":"openai/gpt-4o-mini","messages":[` + strings.TrimSuffix(strings.Repeat(message+",", count), ",") + `]}`
			var ctx fasthttp.RequestCtx
			ctx.Request.SetBodyString(body)
			if _, _, err := prepareChatCompletionRequest(&ctx, nil); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := prepareChatCompletionRequest(&ctx, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestResponsesRequestInputUnmarshalJSONBoundaries(t *testing.T) {
	tests := []struct {
		name string
		data string
		want ResponsesRequestInput
	}{
		{name: "empty string", data: `""`, want: ResponsesRequestInput{ResponsesRequestInputStr: schemas.Ptr("")}},
		{name: "string with whitespace", data: " \t\r\n\"hello\" \t\r\n", want: ResponsesRequestInput{ResponsesRequestInputStr: schemas.Ptr("hello")}},
		{name: "escaped string", data: `"line\n\"quote\"\u4e16\u754c"`, want: ResponsesRequestInput{ResponsesRequestInputStr: schemas.Ptr("line\n\"quote\"\u4e16\u754c")}},
		{name: "null", data: " \t\r\nnull \t\r\n", want: ResponsesRequestInput{ResponsesRequestInputStr: schemas.Ptr("")}},
		{name: "empty array", data: " \t\r\n[] \t\r\n", want: ResponsesRequestInput{ResponsesRequestInputArray: []schemas.ResponsesMessage{}}},
		{
			name: "message array",
			data: `[{"role":"user","content":"hello"}]`,
			want: ResponsesRequestInput{ResponsesRequestInputArray: []schemas.ResponsesMessage{
				{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")}},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Successful input decoding replaces both union fields on reuse.
			got := ResponsesRequestInput{
				ResponsesRequestInputStr:   schemas.Ptr("previous"),
				ResponsesRequestInputArray: []schemas.ResponsesMessage{{ID: schemas.Ptr("old")}},
			}
			if err := got.UnmarshalJSON([]byte(tt.data)); err != nil {
				t.Fatalf("UnmarshalJSON: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("input = %#v, want %#v", got, tt.want)
			}
		})
	}

	invalid := []struct {
		name string
		data string
	}{
		{name: "empty", data: ""},
		{name: "whitespace only", data: " \t\r\n"},
		{name: "object", data: `{}`},
		{name: "number", data: `123`},
		{name: "boolean", data: `true`},
		{name: "non JSON whitespace", data: "\vnull"},
		{name: "truncated null", data: `nul`},
		{name: "truncated string", data: `"unterminated`},
		{name: "invalid escape", data: `"\q"`},
		{name: "truncated array", data: `[`},
		{name: "invalid array item", data: `[{"role":"user","content":"new"},42]`},
		{name: "invalid content", data: `[{"role":"user","content":42}]`},
		{name: "trailing comma", data: `[{},]`},
		{name: "trailing value", data: `"text" false`},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			before := ResponsesRequestInput{ResponsesRequestInputStr: schemas.Ptr("previous")}
			got := before
			err := got.UnmarshalJSON([]byte(tt.data))
			const wantError = "invalid responses request input"
			if err == nil || err.Error() != wantError {
				t.Fatalf("error = %v, want %q", err, wantError)
			}
			if !reflect.DeepEqual(got, before) {
				t.Fatalf("failed decode changed receiver: %#v", got)
			}
		})
	}
}

func TestPrepareResponsesRequestInvalidPayload(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
	}{
		{name: "invalid input type", body: `{"model":"openai/gpt-4o","input":42}`},
		{name: "invalid content type", body: `{"model":"openai/gpt-4o","input":[{"role":"user","content":{}}]}`},
		{name: "malformed input", body: `{"model":"openai/gpt-4o","input":[}`},
		{name: "invalid parameter", body: `{"model":"openai/gpt-4o","input":"hello","temperature":"invalid"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBodyString(tt.body)
			_, _, err := prepareResponsesRequest(ctx, nil)
			if err == nil || err.Error() != "Invalid request payload" {
				t.Fatalf("error = %v, want generic invalid payload error", err)
			}
		})
	}
}

// TestResponsesRequestNullInputBehavior pins that "input": null keeps decoding
// to an empty string rather than erroring. The peek-first union decoder has no
// case for 'n', so null must be handled explicitly or a client sending it gets
// a 400 where it previously got a synthetic empty user message.
func TestResponsesRequestNullInputBehavior(t *testing.T) {
	req := decodeRequest[ResponsesRequest](t, []byte(`{"model":"openai/gpt-4o","input":null}`))

	if req.Input.ResponsesRequestInputStr == nil {
		t.Fatal(`"input": null must decode to an empty string, not leave both union fields nil`)
	}
	if *req.Input.ResponsesRequestInputStr != "" {
		t.Errorf(`"input": null decoded to %q, want ""`, *req.Input.ResponsesRequestInputStr)
	}
}

// TestResponsesMessageContentNullBehavior pins that "content": null decodes to
// an empty string. OpenAI emits null content on assistant turns that carry only
// tool calls, so erroring here would drop valid provider responses.
func TestResponsesMessageContentNullBehavior(t *testing.T) {
	var c schemas.ResponsesMessageContent
	if err := sonic.Unmarshal([]byte(`null`), &c); err != nil {
		t.Fatalf(`"content": null must not error: %v`, err)
	}
	if c.ContentStr == nil {
		t.Fatal(`"content": null must decode to an empty string, not leave both union fields nil`)
	}
	if *c.ContentStr != "" {
		t.Errorf(`"content": null decoded to %q, want ""`, *c.ContentStr)
	}
}

func TestExtractExtraParamsOwnsReturnedData(t *testing.T) {
	tests := []struct {
		name string
		body string
		want map[string]any
	}{
		{
			name: "known fields only",
			body: `{"input":[{"content":"hello"}]}`,
			want: map[string]any{},
		},
		{
			name: "surrounding JSON whitespace",
			body: " \t\r\n" + `{"input":[],"extra":"value"}` + " \t\r\n",
			want: map[string]any{"extra": "value"},
		},
		{
			name: "nested values and escaped keys",
			body: `{"input":[],"plain":"value","escaped\u005fkey":"line\nbreak","nested":{"items":["hello",{"text":"world"}]},"nullable":null,"number":1.5,"enabled":true}`,
			want: map[string]any{
				"plain":       "value",
				"escaped_key": "line\nbreak",
				"nested":      map[string]any{"items": []any{"hello", map[string]any{"text": "world"}}},
				"nullable":    nil,
				"number":      float64(1.5),
				"enabled":     true,
			},
		},
		{
			name: "last duplicate key wins",
			body: `{"input":[],"extra":"first","ex\u0074ra":{"value":"last"}}`,
			want: map[string]any{"extra": map[string]any{"value": "last"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(tt.body)
			extras, err := extractExtraParams(body, map[string]bool{"input": true})
			if err != nil {
				t.Fatalf("extractExtraParams: %v", err)
			}
			if string(body) != tt.body {
				t.Fatal("extractExtraParams modified the request body")
			}
			// FastHTTP reuses its body buffer after the handler returns. Every
			// returned key and nested string must survive that reuse.
			for i := range body {
				body[i] = 'X'
			}
			if !reflect.DeepEqual(extras, tt.want) {
				t.Fatalf("extras after body reuse = %#v, want %#v", extras, tt.want)
			}
		})
	}
}

func TestExtractExtraParamsRejectsMalformedJSON(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
	}{
		{name: "empty body", body: ""},
		{name: "truncated object", body: `{"input":"hello"`},
		{name: "invalid known value", body: `{"input":[}`},
		{name: "invalid extra", body: `{"input":"hello","extra":tru}`},
		{name: "trailing comma", body: `{"input":"hello",}`},
		{name: "trailing value", body: `{"input":"hello"} {}`},
		{name: "trailing non JSON whitespace", body: "{\"input\":\"hello\"}\v"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := extractExtraParams([]byte(tt.body), responsesParamsKnownFields); err == nil {
				t.Fatal("expected malformed JSON to fail")
			}
		})
	}
}

func TestExtractExtraParamsInvalidValuesMatchDecoder(t *testing.T) {
	invalidValues := []struct {
		name  string
		value string
	}{
		{name: "invalid escape", value: `"\q"`},
		{name: "invalid unicode escape", value: `"\u12xz"`},
		{name: "short unicode escape", value: `"\u123"`},
		{name: "nested invalid escape", value: `{"items":["\q"]}`},
		{name: "nested invalid key", value: `{"bad\q":true}`},
		{name: "positive overflow", value: `1e1000`},
		{name: "negative overflow", value: `-1e1000`},
		{name: "float64 boundary overflow", value: `1.7976931348623159e308`},
		{name: "integer overflow", value: strings.Repeat("9", 309)},
		{name: "nested overflow", value: `{"items":[1e1000]}`},
		{name: "overwritten nested overflow", value: `{"value":1e1000,"value":1}`},
	}
	for _, tt := range invalidValues {
		for _, field := range []string{"input", "extra"} {
			for _, overwrite := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/overwrite=%t", tt.name, field, overwrite), func(t *testing.T) {
					body := `{"valid_extra":"keep","` + field + `":` + tt.value
					if overwrite {
						body += `,"` + field + `":null`
					}
					body += `}`
					// Sonic's raw-value validation differs between decoder backends.
					// Preserve that behavior instead of adding a second, stricter parse.
					var raw map[string]json.RawMessage
					decodeErr := sonic.Unmarshal([]byte(body), &raw)
					extras, err := extractExtraParams([]byte(body), map[string]bool{"input": true})
					if (err == nil) != (decodeErr == nil) {
						t.Fatalf("error = %v, decoder error = %v", err, decodeErr)
					}
					if err != nil {
						if extras != nil {
							t.Fatalf("returned partial extras on failure: %#v", extras)
						}
						return
					}
					want := map[string]any{"valid_extra": "keep"}
					if field == "extra" {
						var value any
						if sonic.Unmarshal(raw[field], &value) == nil {
							want[field] = value
						}
					}
					if !reflect.DeepEqual(extras, want) {
						t.Fatalf("extras = %#v, want %#v", extras, want)
					}
				})
			}
		}
	}
	for _, tt := range []struct{ name, body string }{
		{name: "invalid top-level key", body: `{"valid_extra":1,"bad\q":2}`},
		{name: "array root", body: `[]`},
		{name: "string root", body: `"hello"`},
		{name: "number root", body: `123`},
		{name: "boolean root", body: `true`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if extras, err := extractExtraParams([]byte(tt.body), nil); err == nil || extras != nil {
				t.Fatalf("extras = %#v, error = %v; want nil extras and an error", extras, err)
			}
		})
	}
}

func TestExtractExtraParamsValidScalarBoundaries(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value string
		want  any
	}{
		{name: "all escapes", value: `"\"\\\/\b\f\n\r\t\u4e16\u754c"`, want: "\"\\/\b\f\n\r\t世界"},
		{name: "surrogate pair", value: `"\ud83d\ude00"`, want: "😀"},
		{name: "unpaired surrogate", value: `"\ud800"`, want: "\ufffd"},
		{name: "numeric string", value: `"1e1000"`, want: "1e1000"},
		{name: "escaped backslash", value: `"\\q"`, want: `\q`},
		{name: "float64 max", value: `1.7976931348623157e308`, want: float64(1.7976931348623157e308)},
		{name: "negative float64 max", value: `-1.7976931348623157e308`, want: float64(-1.7976931348623157e308)},
		{name: "above int64 max", value: `9223372036854775808`, want: float64(9223372036854775808)},
		{name: "underflow", value: `1e-1000`, want: float64(0)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(`{"input":` + tt.value + `,"extra":` + tt.value + `}`)
			extras, err := extractExtraParams(body, map[string]bool{"input": true})
			if err != nil {
				t.Fatal(err)
			}
			if want := map[string]any{"extra": tt.want}; !reflect.DeepEqual(extras, want) {
				t.Fatalf("extras = %#v, want %#v", extras, want)
			}
		})
	}
	for _, body := range []string{`{}`, `null`} {
		t.Run(body, func(t *testing.T) {
			extras, err := extractExtraParams([]byte(body), nil)
			if err != nil || len(extras) != 0 {
				t.Fatalf("extras = %#v, error = %v; want no extras and no error", extras, err)
			}
		})
	}
}

func benchmarkRequestBody(b *testing.B, fields map[string]any, extraCount int) string {
	b.Helper()
	fields = maps.Clone(fields)
	for i := range extraCount {
		fields[fmt.Sprintf("custom_%d", i)] = map[string]any{
			"enabled": true,
			"values":  []any{1, "two", nil},
		}
	}
	body, err := schemas.MarshalSorted(fields)
	if err != nil {
		b.Fatal(err)
	}
	return string(body)
}

// BenchmarkPrepareSmallRequest exercises the shared prepareRequest path with
// ordinary text payloads and varying numbers of provider-specific parameters.
func BenchmarkPrepareSmallRequest(b *testing.B) {
	for _, extraCount := range []int{0, 1, 32} {
		b.Run(fmt.Sprintf("Responses/extras=%d", extraCount), func(b *testing.B) {
			body := benchmarkRequestBody(b, map[string]any{
				"model": "openai/gpt-4o", "input": "hello", "temperature": 0.7,
			}, extraCount)
			benchmarkPrepareRequest[ResponsesRequest](b, body, responsesParamsKnownFields, extraCount)
		})
		b.Run(fmt.Sprintf("ResponsesArray/extras=%d", extraCount), func(b *testing.B) {
			body := benchmarkRequestBody(b, map[string]any{
				"model": "openai/gpt-4o",
				"input": []map[string]any{{"role": "user", "content": []map[string]any{
					{"type": "input_text", "text": "hello"},
				}}},
				"temperature": 0.7,
			}, extraCount)
			benchmarkPrepareRequest[ResponsesRequest](b, body, responsesParamsKnownFields, extraCount)
		})
		b.Run(fmt.Sprintf("Chat/extras=%d", extraCount), func(b *testing.B) {
			body := benchmarkRequestBody(b, map[string]any{
				"model":       "openai/gpt-4o",
				"messages":    []map[string]any{{"role": "user", "content": "hello"}},
				"temperature": 0.7,
			}, extraCount)
			benchmarkPrepareRequest[ChatRequest](b, body, chatParamsKnownFields, extraCount)
		})
		b.Run(fmt.Sprintf("Embedding/extras=%d", extraCount), func(b *testing.B) {
			body := benchmarkRequestBody(b, map[string]any{
				"model": "openai/text-embedding-3-small", "input": "hello", "dimensions": 256,
			}, extraCount)
			benchmarkPrepareRequest[EmbeddingRequest](b, body, embeddingParamsKnownFields, extraCount)
		})
	}
}

func benchmarkPrepareRequest[T baseRequest](b *testing.B, body string, known map[string]bool, extraCount int) {
	b.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(body)
	// Warm the decoder and verify the fixture before timing.
	_, base, err := prepareRequest[T](ctx, nil, known)
	if err != nil {
		b.Fatal(err)
	}
	if base.Provider != schemas.OpenAI || len(base.ExtraParams) != extraCount {
		b.Fatalf("unexpected decoded request: %#v", base)
	}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := prepareRequest[T](ctx, nil, known); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkExtractExtraParams isolates the shared extractor from typed decoding.
func BenchmarkExtractExtraParams(b *testing.B) {
	for _, tt := range []struct {
		name       string
		fields     map[string]any
		extraCount int
	}{
		{name: "knownOnly", fields: map[string]any{"model": "openai/gpt-4o", "input": "hello", "temperature": 0.7}},
		{name: "oneExtra", fields: map[string]any{"input": "hello"}, extraCount: 1},
		{name: "manyExtras", fields: map[string]any{"input": "hello"}, extraCount: 32},
		{name: "largeKnown", fields: map[string]any{"input": strings.Repeat("A", 1<<20)}, extraCount: 1},
		{name: "largeExtra", fields: map[string]any{"input": "hello", "large": strings.Repeat("A", 1<<20)}},
	} {
		b.Run(tt.name, func(b *testing.B) {
			body := []byte(benchmarkRequestBody(b, tt.fields, tt.extraCount))
			wantCount := tt.extraCount
			if _, ok := tt.fields["large"]; ok {
				wantCount++
			}
			extras, err := extractExtraParams(body, responsesParamsKnownFields)
			if err != nil {
				b.Fatal(err)
			}
			if len(extras) != wantCount {
				b.Fatalf("extra count = %d, want %d", len(extras), wantCount)
			}
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := extractExtraParams(body, responsesParamsKnownFields); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkExtractExtraParamsNestedKnown covers small conversations where
// materializing known message objects can outweigh the cost of raw decoding.
func BenchmarkExtractExtraParamsNestedKnown(b *testing.B) {
	for _, count := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("messages=%d", count), func(b *testing.B) {
			message := `{"role":"user","content":[{"type":"input_text","text":"hello"}]}`
			body := []byte(`{"input":[` + strings.TrimSuffix(strings.Repeat(message+",", count), ",") + `]}`)
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				extras, err := extractExtraParams(body, responsesParamsKnownFields)
				if err != nil {
					b.Fatal(err)
				}
				if len(extras) != 0 {
					b.Fatalf("unexpected extras: %#v", extras)
				}
			}
		})
	}
}

// buildResponsesBody returns a Responses API JSON body of roughly targetMiB
// mebibytes, shaped like a real multimodal conversation: an input array whose
// bulk is base64-ish image data — the common trigger for large request bodies.
func buildResponsesBody(targetMiB int) string {
	const chunkSize = 64 * 1024
	blob := strings.Repeat("A", chunkSize)
	messages := targetMiB * 1024 * 1024 / chunkSize

	var b strings.Builder
	b.WriteString(`{"model":"openai/gpt-4o","stream":false,"temperature":0.7,"input":[`)
	for i := 0; i < messages; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b,
			`{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,%s"}]}`,
			blob,
		)
	}
	b.WriteString(`],"unknown_passthrough_field":{"nested":"value"}}`)
	return b.String()
}

// BenchmarkResponsesRequestDecode measures per-request allocation for the
// full prepareRequest path, which includes unmarshal + model resolution +
// extra-param extraction. B/op measures cumulative allocations, not retained
// heap or peak memory.
func BenchmarkResponsesRequestDecode(b *testing.B) {
	for _, sizeMiB := range []int{1, 8, 32} {
		body := buildResponsesBody(sizeMiB)

		// Build the request once outside the timed loop: SetBodyString copies the
		// whole body, which would otherwise dominate the reported B/op.
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetBodyString(body)

		b.Run(fmt.Sprintf("body=%dMiB", sizeMiB), func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			b.ResetTimer()

			for i := 0; i < b.N; i++ {
				_, _, err := prepareRequest[ResponsesRequest](ctx, nil, responsesParamsKnownFields)
				if err != nil {
					b.Fatalf("prepareRequest: %v", err)
				}
			}
		})
	}
}

// BenchmarkSingleFullBodyParse measures decoding the same bodies into a raw
// field map. It omits typed and nested decoding, model resolution, and extra
// parameter extraction, so allocation ratios do not indicate parse counts.
func BenchmarkSingleFullBodyParse(b *testing.B) {
	for _, sizeMiB := range []int{1, 8, 32} {
		// Convert once outside the timed loop: []byte(body) copies the whole
		// body, which would otherwise be measured on every iteration.
		bodyBytes := []byte(buildResponsesBody(sizeMiB))

		b.Run(fmt.Sprintf("body=%dMiB", sizeMiB), func(b *testing.B) {
			b.SetBytes(int64(len(bodyBytes)))
			b.ReportAllocs()
			b.ResetTimer()

			for i := 0; i < b.N; i++ {
				var raw map[string]sonic.NoCopyRawMessage
				if err := sonic.Unmarshal(bodyBytes, &raw); err != nil {
					b.Fatalf("unmarshal: %v", err)
				}
			}
		})
	}
}

// TestSDKFidelityPrepareDecisionRequestNullState pins #7599 on the Bifrost-native
// /v1/decisions route: {"state": null} is a valid map-form decision input
// (TypeSafe's EntryType allows null) and must not be confused with an absent
// state, which stays a 400. The normalized body follows the same rule for
// "input".
func TestSDKFidelityPrepareDecisionRequestNullState(t *testing.T) {
	questions := `"questions":{"q":{"kind":"noul","instructions":"Evaluate this state."}}`

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"model":"typesafe/jev-1.13.0","state":null,` + questions + `}`)
	req, err := prepareDecisionMapFormRequest(ctx, nil)
	if err != nil {
		t.Fatalf("null state must be accepted, got %v", err)
	}
	if !req.Input.IsEmpty() {
		t.Errorf("null state must stay null, got %#v", req.Input)
	}

	missing := &fasthttp.RequestCtx{}
	missing.Request.SetBodyString(`{"model":"typesafe/jev-1.13.0",` + questions + `}`)
	if _, err := prepareDecisionMapFormRequest(missing, nil); err == nil || !strings.Contains(err.Error(), "state is required") {
		t.Fatalf("absent state must still be rejected, got %v", err)
	}

	listQuestions := `"questions":[{"type":"predicate","name":"q","instructions":"Evaluate this input."}]`
	nullInput := &fasthttp.RequestCtx{}
	nullInput.Request.SetBodyString(`{"model":"typesafe/jev-1.13.0","input":null,` + listQuestions + `}`)
	if req, _, err := prepareDecisionRequest(nullInput, nil); err != nil || !req.Input.IsEmpty() {
		t.Fatalf("null input must be accepted and stay null, got %v %#v", err, req)
	}
	missingInput := &fasthttp.RequestCtx{}
	missingInput.Request.SetBodyString(`{"model":"typesafe/jev-1.13.0",` + listQuestions + `}`)
	if _, _, err := prepareDecisionRequest(missingInput, nil); err == nil || !strings.Contains(err.Error(), "input is required") {
		t.Fatalf("absent input must be rejected, got %v", err)
	}
}

// decisionMultipart builds a multipart /v1/decisions body from the request JSON and
// file parts, given in order as name and bytes pairs.
func decisionMultipart(t *testing.T, request string, files ...string) *fasthttp.RequestCtx {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormField("request")
	require.NoError(t, err)
	_, _ = part.Write([]byte(request))
	for i := 0; i+1 < len(files); i += 2 {
		file, err := writer.CreateFormFile(files[i], files[i]+".png")
		require.NoError(t, err)
		_, _ = file.Write([]byte(files[i+1]))
	}
	require.NoError(t, writer.Close())
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetContentType(writer.FormDataContentType())
	ctx.Request.SetBody(buf.Bytes())
	return ctx
}

// TestPrepareDecisionRequestMultipart pins multipart on /v1/decisions: the request
// part decodes as a JSON body does, and each image part sent by reference takes the
// bytes of the file part its name points at. A name in a JSON request, a name with
// no file part, two parts naming one file, and a file nothing names are each a 400.
func TestPrepareDecisionRequestMultipart(t *testing.T) {
	request := func(parts string) string {
		return `{"model":"typesafe/jev-1.14.0","input":[{"role":"user","content":[{"type":"input_text","text":{"photo":"r-a"}},` + parts + `]}],"questions":[{"type":"predicate","name":"q"}]}`
	}
	named := request(`{"type":"input_image","id":"r-a","name":"photo"}`)

	req, mapForm, err := prepareDecisionRequest(decisionMultipart(t, named, "photo", "PNG-BYTES"), nil)
	require.NoError(t, err)
	assert.False(t, mapForm)
	image := req.Input.Messages[0].Content.Parts[1]
	assert.Equal(t, "PNG-BYTES", string(image.Data.File))
	assert.Equal(t, "photo", *image.Name)
	assert.Equal(t, schemas.Typesafe, req.Provider)

	_, _, err = prepareDecisionRequest(decisionMultipart(t, request(`{"type":"input_image","id":"r-a","name":"photo","data":"QUJD"}`), "photo", "FILE"), nil)
	require.NoError(t, err, "a file part takes precedence over data")

	for name, ctx := range map[string]*fasthttp.RequestCtx{
		"needs a multipart request":                          jsonDecisionCtx(named),
		"which the request does not carry":                   decisionMultipart(t, named, "other", "x"),
		"is not named by any input_image or input_file part": decisionMultipart(t, request(`{"type":"input_image","id":"r-a","data":"QUJD"}`), "photo", "x"),
		"both name part":                                     decisionMultipart(t, request(`{"type":"input_image","id":"r-a","name":"photo"},{"type":"input_image","id":"r-b","name":"photo"}`), "photo", "x"),
		`requires a "request" part`:                          decisionMultipartWithoutRequest(t),
	} {
		_, _, err := prepareDecisionRequest(ctx, nil)
		assert.ErrorContains(t, err, name)
	}
}

// TestPrepareDecisionRequestMultipartFile pins an input_file sent as a multipart
// file part: it takes the raw bytes of the file part its name points at, as an
// image sent by reference does, so a large video never travels as base64. A name
// in a JSON request, a name with no file part, and a name next to data or a url,
// which would send the bytes two ways, are each a 400.
func TestPrepareDecisionRequestMultipartFile(t *testing.T) {
	request := func(part string) string {
		return `{"model":"gemini/gemini-decision-1","input":[{"role":"user","content":[{"type":"input_text","text":"Unboxing clip."},` + part + `]}],"questions":[{"type":"predicate","name":"q","instructions":"Is the box damaged?"}]}`
	}
	named := request(`{"type":"input_file","name":"clip","mime_type":"video/mp4"}`)

	req, _, err := prepareDecisionRequest(decisionMultipart(t, named, "clip", "MP4-BYTES"), nil)
	require.NoError(t, err)
	file := req.Input.Messages[0].Content.Parts[1]
	assert.Equal(t, "MP4-BYTES", string(file.Data.File))
	assert.Equal(t, "video/mp4", *file.MimeType)
	assert.NoError(t, file.ValidateFile())
	assert.Equal(t, schemas.Gemini, req.Provider)

	for name, ctx := range map[string]*fasthttp.RequestCtx{
		"needs a multipart request":        jsonDecisionCtx(named),
		"which the request does not carry": decisionMultipart(t, named, "other", "x"),
		"send its bytes one way":           decisionMultipart(t, request(`{"type":"input_file","name":"clip","url":"https://example.com/a.mp4","mime_type":"video/mp4"}`), "clip", "x"),
	} {
		_, _, err := prepareDecisionRequest(ctx, nil)
		assert.ErrorContains(t, err, name)
	}
}

// TestUnifiedGeminiDecisionMedia exercises the registered route through the provider HTTP client.
func TestUnifiedGeminiDecisionMedia(t *testing.T) {
	captured := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1beta/decisions", r.URL.Path)
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		select {
		case captured <- string(raw):
		default:
			t.Error("unexpected extra provider request")
		}
		w.Header().Set("Content-Type", "application/json")
		if gjson.GetBytes(raw, "input").String() == "blocked" {
			io.WriteString(w, `{"answers":{},"prompt_feedback":{"block_reason":"safety","block_reason_message":"Input blocked."}}`)
			return
		}
		io.WriteString(w, `{"answers":{"q":{"type":"noul","noul":0.9,"confidence":0.9}}}`)
	}))
	defer upstream.Close()
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
		Account: geminiLiveAccount{baseURL: upstream.URL + "/v1beta"}, Logger: bifrost.NewNoOpLogger(),
	})
	require.NoError(t, err)
	defer client.Shutdown()
	r := router.New()
	inference, err := NewInferenceHandler(nil, client, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}))
	require.NoError(t, err)
	inference.RegisterRoutes(r)
	send := func(t *testing.T, ctx *fasthttp.RequestCtx) string {
		t.Helper()
		ctx.Request.Header.SetMethod(http.MethodPost)
		ctx.Request.SetRequestURI("/v1/decisions")
		r.Handler(ctx)
		require.Len(t, captured, 1, "%s", ctx.Response.Body())
		req := <-captured
		assert.Equal(t, "gemini-decision-2", gjson.Get(req, "model").String())
		return gjson.Get(req, "input").Raw
	}
	request := func(input string) string {
		return `{"model":"gemini/gemini-decision-2","input":` + input + `,"questions":[{"type":"predicate","name":"q","instructions":"Is this an invoice?"}]}`
	}
	for _, tc := range []struct{ name, parts, want string }{
		{"inline PDF", `{"type":"input_file","mime_type":"application/pdf","data":"JVBERg==","detail":"high","processing":{"page_options":{"start_page":2,"end_page":4,"content_layers":["page_text"]}}}`,
			`[{"type":"document","mime_type":"application/pdf","data":"JVBERg==","resolution":"high","processing":{"type":"static","page_options":{"start_page":2,"end_page":4,"content_layers":["page_text"]}}}]`},
		{"PDF URL", `{"type":"input_file","url":"https://example.org/invoice.pdf","mime_type":"application/pdf","processing":{"page_options":{"start_page":1}}}`,
			`[{"type":"document","mime_type":"application/pdf","uri":"https://example.org/invoice.pdf","processing":{"type":"static","page_options":{"start_page":1}}}]`},
		{"multipart PDF", `{"type":"input_file","name":"doc","mime_type":"application/pdf","processing":{"page_options":{"end_page":3,"content_layers":["page_image"]}}}`,
			`[{"type":"document","mime_type":"application/pdf","data":"JVBERg==","processing":{"type":"static","page_options":{"end_page":3,"content_layers":["page_image"]}}}]`},
		{"multipart video", `{"type":"input_file","name":"clip","mime_type":"video/mp4","video_name":"demo","processing":{"type":"static","start_offset":"1.5s","end_offset":"4s","fps":2,"content_layers":["frames"]}}`,
			`[{"type":"video","name":"demo","mime_type":"video/mp4","data":"YWJj","processing":{"type":"static","start_offset":"1.5s","end_offset":"4s","fps":2,"content_layers":["frames"]}}]`},
		{"L16 audio URL", `{"type":"input_file","url":"https://example.org/a.l16","mime_type":"audio/L16","channels":2,"sample_rate":16000,"processing":{"start_offset":"1s","end_offset":"2s"}}`,
			`[{"type":"audio","uri":"https://example.org/a.l16","mime_type":"audio/L16","channels":2,"sample_rate":16000,"processing":{"type":"static","start_offset":"1s","end_offset":"2s"}}]`},
		{"spreadsheet", `{"type":"input_file","url":"https://example.org/a.xls","mime_type":"application/vnd.ms-excel","processing":{"spreadsheet_options":{"sheet_index":1,"visible_cells":"A1:B3","content_layers":["data","formulas"]}}}`,
			`[{"type":"document","uri":"https://example.org/a.xls","mime_type":"application/vnd.ms-excel","processing":{"type":"static","spreadsheet_options":{"sheet_index":1,"visible_cells":"A1:B3","content_layers":["data","formulas"]}}}]`},
		{"citations", `{"type":"input_text","text":"See "},{"type":"input_text","text":"invoice","annotations":[{"type":"file_citation","file_id":"files/1","start_index":0,"end_index":7}]},{"type":"input_image","image_url":"https://example.org/asset","mime_type":"image/png","annotations":[{"type":"url_citation","url":"https://example.org"}]}`,
			`[{"type":"text","text":"See "},{"type":"text","text":"invoice","annotations":[{"type":"file_citation","document_uri":"files/1","start_index":0,"end_index":7}]},{"type":"image","mime_type":"image/png","uri":"https://example.org/asset","annotations":[{"type":"url_citation","url":"https://example.org"}]}]`},
		{"annotated output text", `{"type":"output_text","text":"invoice","annotations":[{"type":"url_citation","url":"https://example.org","start_index":0,"end_index":7}]}`,
			`[{"type":"text","text":"invoice","annotations":[{"type":"url_citation","url":"https://example.org","start_index":0,"end_index":7}]}]`},
		{"defaults", `{"type":"input_file","mime_type":"application/pdf","data":"JVBERg=="}`,
			`[{"type":"document","mime_type":"application/pdf","data":"JVBERg=="}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := request(`[{"role":"user","content":[` + tc.parts + `]}]`)
			ctx := jsonDecisionCtx(body)
			ctx.Request.Header.SetContentType("application/json")
			switch tc.name {
			case "multipart PDF":
				ctx = decisionMultipart(t, body, "doc", "%PDF")
			case "multipart video":
				ctx = decisionMultipart(t, body, "clip", "abc")
			}
			got := send(t, ctx)
			require.Equal(t, http.StatusOK, ctx.Response.StatusCode(), "%s", ctx.Response.Body())
			assert.JSONEq(t, tc.want, got)
			assert.Equal(t, 0.9, gjson.GetBytes(ctx.Response.Body(), "answers.0.probability").Float())
		})
	}
	ctx := jsonDecisionCtx(request(`"blocked"`))
	ctx.Request.Header.SetContentType("application/json")
	send(t, ctx)
	assert.Equal(t, http.StatusBadRequest, ctx.Response.StatusCode())
	assert.Equal(t, "safety", gjson.GetBytes(ctx.Response.Body(), "error.code").String())
	assert.Equal(t, "Input blocked.", gjson.GetBytes(ctx.Response.Body(), "error.message").String())
}

func jsonDecisionCtx(body string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(body)
	return ctx
}

func decisionMultipartWithoutRequest(t *testing.T) *fasthttp.RequestCtx {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	file, err := writer.CreateFormFile("photo", "photo.png")
	require.NoError(t, err)
	_, _ = file.Write([]byte("x"))
	require.NoError(t, writer.Close())
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetContentType(writer.FormDataContentType())
	ctx.Request.SetBody(buf.Bytes())
	return ctx
}

// TestPrepareDecisionRequestPicksBodyForm pins how /v1/decisions reads its two
// bodies: the normalized body first, and the deprecated map form only when the
// body does not decode as it (map-form questions are an object, not a list).
// A "state" sent with the normalized body is dropped, not forwarded.
func TestPrepareDecisionRequestPicksBodyForm(t *testing.T) {
	const model = `"model":"typesafe/jev-1.13.0",`
	cases := map[string]struct {
		body    string
		mapForm bool
		wantErr string
	}{
		"normalized":               {body: `{` + model + `"input":"s","questions":[{"type":"predicate","name":"q"}]}`},
		"map form":                 {body: `{` + model + `"state":"s","questions":{"q":{"kind":"noul"}}}`, mapForm: true},
		"map form without state":   {body: `{` + model + `"questions":{"q":{"kind":"noul"}}}`, wantErr: "state is required"},
		"state without questions":  {body: `{` + model + `"state":"s"}`, wantErr: "input is required"},
		"normalized without input": {body: `{` + model + `"questions":[{"type":"predicate","name":"q"}]}`, wantErr: "input is required"},
		"malformed normalized":     {body: `{` + model + `"input":7,"questions":[{"type":"predicate","name":"q"}]}`, wantErr: "Invalid request payload"},
		"state with input":         {body: `{` + model + `"state":"s","input":"s","questions":[{"type":"predicate"}]}`},
		"state with a list":        {body: `{` + model + `"state":"s","questions":[{"type":"predicate"}]}`, wantErr: "input is required"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBodyString(tc.body)
			_, mapForm, err := prepareDecisionRequest(ctx, nil)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.mapForm, mapForm)
		})
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{` + model + `"state":"stale","input":"s","questions":[{"type":"predicate"}]}`)
	req, _, err := prepareDecisionRequest(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, "s", *req.Input.Text)
	assert.NotContains(t, req.ExtraParams, "state", "a stray state must not reach the provider as an extension")
}

// TestPrepareDecisionRequestPromptCache pins that /v1/decisions reads the
// prompt-cache settings into typed fields rather than leaving them as
// extensions, which reach a provider only under the passthrough flag.
func TestPrepareDecisionRequestPromptCache(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"model":"openai/gpt-6-luna","input":"s","questions":[{"type":"predicate","name":"q"}],"prompt_cache_key":"tenant-1","prompt_cache_options":{"mode":"explicit","ttl":"30m"}}`)
	req, _, err := prepareDecisionRequest(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, "tenant-1", *req.PromptCacheKey)
	assert.Equal(t, &schemas.PromptCacheOptions{Mode: schemas.Ptr("explicit"), TTL: schemas.Ptr("30m")}, req.PromptCacheOptions)
	assert.NotContains(t, req.ExtraParams, "prompt_cache_key")
	assert.NotContains(t, req.ExtraParams, "prompt_cache_options")
}

// TestPrepareChatAndResponsesRequestPromptCacheOptions pins that /v1/chat/completions
// and /v1/responses read prompt_cache_options only into the typed field. Left in
// ExtraParams, passthrough re-sends it to every fallback provider, which Vertex and
// Anthropic reject as an unknown field.
func TestPrepareChatAndResponsesRequestPromptCacheOptions(t *testing.T) {
	want := &schemas.PromptCacheOptions{Mode: new("implicit")}

	t.Run("chat", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetBodyString(`{"model":"openai/gpt-5.6-luna","messages":[{"role":"user","content":"hi"}],"prompt_cache_options":{"mode":"implicit"}}`)
		_, req, err := prepareChatCompletionRequest(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, want, req.Params.PromptCacheOptions)
		assert.NotContains(t, req.Params.ExtraParams, "prompt_cache_options")
	})

	t.Run("responses", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetBodyString(`{"model":"openai/gpt-5.6-luna","input":"hi","prompt_cache_options":{"mode":"implicit"}}`)
		_, req, err := prepareResponsesRequest(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, want, req.Params.PromptCacheOptions)
		assert.NotContains(t, req.Params.ExtraParams, "prompt_cache_options")
	})
}

// TestPrepareDecisionMapFormRequestNormalizes pins that a map-form body
// becomes the normalized request: questions in wire order and named after
// their keys, noul as predicate keeping its criteria, options as choices, and
// score levels labelled by index, with the state as the input.
func TestPrepareDecisionMapFormRequestNormalizes(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"model":"typesafe/jev-1.13.0","state":{"ticket":"refund"},"questions":{
		"urgency":{"kind":"score","instructions":"How urgent?","criteria":["low","high"]},
		"angry":{"kind":"noul","instructions":"Angry?","criteria":{"true":"upset"}},
		"category":{"kind":"choice","criteria":{"billing":"money","bug":null}}
	}}`)
	req, err := prepareDecisionMapFormRequest(ctx, nil)
	require.NoError(t, err)

	assert.Equal(t, schemas.Typesafe, req.Provider)
	assert.Equal(t, schemas.OrderedDecisionJSON(`{"ticket":"refund"}`), req.Input.Structured)
	require.Len(t, req.Questions, 3)
	urgency, angry, category := req.Questions[0], req.Questions[1], req.Questions[2]
	assert.Equal(t, "angry", *angry.Name)
	assert.Equal(t, schemas.DecisionTypePredicate, angry.Type)
	assert.Equal(t, &schemas.DecisionCriteria{True: schemas.NewDecisionText("upset")}, angry.Criteria)
	require.Len(t, category.Choices, 2)
	assert.Equal(t, "billing", *category.Choices[0].Value.Str)
	assert.Nil(t, category.Choices[1].Description)
	require.Len(t, urgency.Levels, 2)
	assert.Equal(t, schemas.DecisionLevel{Label: "1", Description: schemas.NewDecisionText("high")}, urgency.Levels[1])

	bad := &fasthttp.RequestCtx{}
	bad.Request.SetBodyString(`{"model":"typesafe/jev-1.13.0","state":"s","questions":{"q":{"kind":"ranking"}}}`)
	_, err = prepareDecisionMapFormRequest(bad, nil)
	assert.ErrorContains(t, err, "unsupported kind")
}

// TestPrepareDecisionRequestReadsNormalizedBody pins the normalized body: a
// string input is text, an array is messages, an object is structured input,
// and questions keep their order and list-only details.
func TestPrepareDecisionRequestReadsNormalizedBody(t *testing.T) {
	questions := `"questions":[
		{"type":"choice","name":"refund","instructions":"Refund?","choices":[{"value":true,"description":"yes"},{"value":false}]},
		{"type":"score","instructions":"Rate","levels":[{"label":"Low"},{"label":"High","description":"urgent"}]}
	]`
	for name, tc := range map[string]struct {
		input string
		check func(t *testing.T, input schemas.DecisionInput)
	}{
		"text": {`"I was charged twice."`, func(t *testing.T, input schemas.DecisionInput) {
			assert.Equal(t, "I was charged twice.", *input.Text)
		}},
		"messages": {`[{"role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]`, func(t *testing.T, input schemas.DecisionInput) {
			require.Len(t, input.Messages, 1)
			assert.Equal(t, schemas.DecisionInputPartTypeImage, input.NonTextPartType())
		}},
		"structured": {`{"ticket":"refund"}`, func(t *testing.T, input schemas.DecisionInput) {
			assert.Equal(t, schemas.OrderedDecisionJSON(`{"ticket":"refund"}`), input.Structured)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBodyString(`{"model":"typesafe/jev-1.13.0","safety_identifier":"user-1","input":` + tc.input + `,` + questions + `}`)
			req, mapForm, err := prepareDecisionRequest(ctx, nil)
			require.NoError(t, err)
			assert.False(t, mapForm)
			tc.check(t, req.Input)
			assert.Equal(t, "user-1", *req.SafetyIdentifier)
			require.Len(t, req.Questions, 2)
			assert.True(t, *req.Questions[0].Choices[0].Value.Bool)
			assert.Nil(t, req.Questions[1].Name)
			assert.Equal(t, "High", req.Questions[1].Levels[1].Label)
		})
	}
}

// TestDecisionMapFormResponseWire pins the exact map-form response callers
// parse: answers keyed by name with kind and value, probabilities keyed by
// option or level index, and Laya fields under their own names. A refusal
// keeps its kind with a null value. The payloads are synthetic.
func TestDecisionMapFormResponseWire(t *testing.T) {
	answerConfidence := 0.97
	resp := &schemas.BifrostDecisionResponse{
		Model: "jev-1.13.0",
		Answers: []schemas.DecisionAnswer{
			{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("angry"), Probability: schemas.Ptr(0.25)},
			{Type: schemas.DecisionTypeChoice, Name: schemas.Ptr("category"), Choice: &schemas.DecisionScalar{Str: schemas.Ptr("billing")}, Confidence: schemas.Ptr(0.8),
				Probabilities: []schemas.DecisionProbability{
					{Value: schemas.DecisionScalar{Str: schemas.Ptr("billing")}, Probability: 0.9},
					{Value: schemas.DecisionScalar{Str: schemas.Ptr("bug")}, Probability: 0.1},
				}, AnswerConfidence: &answerConfidence},
			{Type: schemas.DecisionTypeScore, Name: schemas.Ptr("urgency"), Score: schemas.Ptr(1.5),
				Probabilities: []schemas.DecisionProbability{
					{Value: schemas.DecisionScalar{Num: schemas.Ptr(0.0)}, Label: schemas.Ptr("0"), Probability: 0.5},
					{Value: schemas.DecisionScalar{Num: schemas.Ptr(2.0)}, Label: schemas.Ptr("2"), Probability: 0.5},
				}, Legend: map[string]any{"0": "low", "2": "high"}},
			{Type: schemas.DecisionTypeRefusal, Name: schemas.Ptr("declined")},
			{Type: schemas.DecisionTypeBox, Name: schemas.Ptr("mug"), Box: &schemas.DecisionBox{Top: 0.25, Bottom: 0.82, Left: 0.44, Right: 0.84}, Confidence: schemas.Ptr(0.92)},
		},
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 3, TotalTokens: 3},
	}

	encoded, err := schemas.MarshalSorted(toDecisionMapFormResponse(resp))
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(encoded, &wire))
	assert.ElementsMatch(t, []string{"model", "answers", "usage", "extra_fields"}, keysOf(wire))
	assert.Equal(t, map[string]any{
		"angry":    map[string]any{"kind": "noul", "value": 0.25},
		"category": map[string]any{"kind": "choice", "value": "billing", "confidence": 0.8, "probabilities": map[string]any{"billing": 0.9, "bug": 0.1}, "answer_confidence": 0.97},
		"urgency":  map[string]any{"kind": "score", "value": 1.5, "probabilities": map[string]any{"0": 0.5, "2": 0.5}, "legend": map[string]any{"0": "low", "2": "high"}},
		"declined": map[string]any{"kind": "refusal", "value": nil},
		"mug":      map[string]any{"kind": "box", "value": map[string]any{"top": 0.25, "bottom": 0.82, "left": 0.44, "right": 0.84}, "confidence": 0.92},
	}, wire["answers"])
	assert.False(t, strings.Contains(string(encoded), `"type":"noul"`), "the map form reports kind, not Typesafe's type")
	assert.Nil(t, toDecisionMapFormResponse(nil))
}

// keysOf returns a map's keys.
func keysOf(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

// TestPrepareResponsesRequestTypesAccessPrograms pins OpenAI's Daybreak
// access_programs selector as a typed Responses field. Left untyped it landed in
// ExtraParams and only reached OpenAI under x-bf-passthrough-extra-params, so a
// client asking for daybreak_blue (or opting down to standard) was silently
// served the model's default program.
func TestPrepareResponsesRequestTypesAccessPrograms(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"model":"openai/gpt-6.1-terra","input":"hi","access_programs":{"cyber":"daybreak_blue"}}`)
	_, req, err := prepareResponsesRequest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := req.Params.ExtraParams["access_programs"]; ok {
		t.Errorf("access_programs must be a typed field, not an extra param")
	}
	body, err := providerUtils.MarshalSorted(openai.ToOpenAIResponsesRequest(nil, req))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"access_programs":{"cyber":"daybreak_blue"}`) {
		t.Errorf("access_programs did not reach the OpenAI body without the passthrough header: %s", body)
	}
}

func TestDecisionMapFormStateRetainsOrderedCompactJSON(t *testing.T) {
	const state = `{ "z": 9007199254740993, "a": [ 1, 2 ] }`
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"model":"openai/test","state":` + state +
		`,"questions":{"q":{"kind":"noul","instructions":"Check state."}}}`)
	req, err := prepareDecisionMapFormRequest(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := providerUtils.MarshalSorted(req.Input.Structured)
	want := `{"z":9007199254740993,"a":[1,2]}`
	if err != nil || string(wire) != want {
		t.Fatalf("state = %s, err = %v, want %s", wire, err, want)
	}
	openAIRequest, err := openai.ToOpenAIDecisionRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if openAIRequest.Input.Text == nil {
		t.Fatal("missing OpenAI prompt")
	}
	if got := *openAIRequest.Input.Text; got != want {
		t.Fatalf("OpenAI prompt = %s, want %s", got, want)
	}
}
