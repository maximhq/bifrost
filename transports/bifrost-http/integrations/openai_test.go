package integrations

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/providers/vertex"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/plugins/semanticcache"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// buildFileUploadCtx builds a fasthttp request context carrying a multipart
// file upload body with the given extra form fields.
func buildFileUploadCtx(t *testing.T, fields map[string]string) *fasthttp.RequestCtx {
	t.Helper()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "test.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("fake-png-bytes")); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("purpose", "vision"); err != nil {
		t.Fatal(err)
	}
	for k, v := range fields {
		if err := writer.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetContentType(writer.FormDataContentType())
	ctx.Request.SetBody(body.Bytes())
	return ctx
}

func TestParseOpenAIFileUploadMultipartRequest_ExpiresAfter(t *testing.T) {
	tests := []struct {
		name    string
		fields  map[string]string
		want    *schemas.FileExpiresAfter
		wantErr bool
	}{
		{
			name: "both fields present",
			fields: map[string]string{
				"expires_after[anchor]":  "created_at",
				"expires_after[seconds]": "3600",
			},
			want: &schemas.FileExpiresAfter{Anchor: "created_at", Seconds: 3600},
		},
		{
			name:   "neither field present",
			fields: nil,
			want:   nil,
		},
		{
			// Partial input is passed through; the upstream provider rejects it.
			name: "anchor only",
			fields: map[string]string{
				"expires_after[anchor]": "created_at",
			},
			want: &schemas.FileExpiresAfter{Anchor: "created_at", Seconds: 0},
		},
		{
			name: "seconds only",
			fields: map[string]string{
				"expires_after[seconds]": "3600",
			},
			want: &schemas.FileExpiresAfter{Anchor: "", Seconds: 3600},
		},
		{
			// Out-of-range values are passed through; the upstream provider rejects them.
			name: "out-of-range seconds",
			fields: map[string]string{
				"expires_after[anchor]":  "created_at",
				"expires_after[seconds]": "100",
			},
			want: &schemas.FileExpiresAfter{Anchor: "created_at", Seconds: 100},
		},
		{
			name: "non-numeric seconds",
			fields: map[string]string{
				"expires_after[anchor]":  "created_at",
				"expires_after[seconds]": "not-a-number",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := buildFileUploadCtx(t, tt.fields)
			uploadReq := &schemas.BifrostFileUploadRequest{}
			err := parseOpenAIFileUploadMultipartRequest(ctx, uploadReq)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if uploadReq.Purpose != schemas.FilePurpose("vision") {
				t.Errorf("purpose = %q, want %q", uploadReq.Purpose, "vision")
			}
			if tt.want == nil {
				if uploadReq.ExpiresAfter != nil {
					t.Errorf("ExpiresAfter = %+v, want nil", uploadReq.ExpiresAfter)
				}
				return
			}
			if uploadReq.ExpiresAfter == nil {
				t.Fatal("ExpiresAfter is nil, expected it to be populated")
			}
			if *uploadReq.ExpiresAfter != *tt.want {
				t.Errorf("ExpiresAfter = %+v, want %+v", *uploadReq.ExpiresAfter, *tt.want)
			}
		})
	}
}

// buildTranscriptionMultipartCtx builds a fasthttp request context carrying
// a multipart transcription upload body with the given extra form fields.
// Fields with multiple values (e.g. repeated "timestamp_granularities[]")
// are written once per slice element, preserving order.
func buildTranscriptionMultipartCtx(t *testing.T, fields map[string][]string) *fasthttp.RequestCtx {
	t.Helper()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("model", "gpt-4o-transcribe-diarize"); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("file", "sample.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("fake-audio-bytes")); err != nil {
		t.Fatal(err)
	}
	for k, values := range fields {
		for _, v := range values {
			if err := writer.WriteField(k, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetContentType(writer.FormDataContentType())
	ctx.Request.SetBody(body.Bytes())
	return ctx
}

func TestParseTranscriptionMultipartRequest_ExtraParamsPassthrough(t *testing.T) {
	ctx := buildTranscriptionMultipartCtx(t, map[string][]string{
		"diarize":            {"true"},      // ElevenLabs-specific: JSON-decodable (bool)
		"num_speakers":       {"2"},         // ElevenLabs-specific: JSON-decodable (number)
		"unstructured_extra": {"not-json{"}, // falls back to raw string on decode failure
		"chunking_strategy":  {"auto"},      // has its own dedicated handling; must not also appear via the generic passthrough
	})

	req := &openai.OpenAITranscriptionRequest{}
	if err := parseTranscriptionMultipartRequest(ctx, req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if req.ExtraParams["diarize"] != true {
		t.Errorf("ExtraParams[diarize] = %#v, want true (bool)", req.ExtraParams["diarize"])
	}
	if req.ExtraParams["num_speakers"] != float64(2) {
		t.Errorf("ExtraParams[num_speakers] = %#v, want float64(2)", req.ExtraParams["num_speakers"])
	}
	if req.ExtraParams["unstructured_extra"] != "not-json{" {
		t.Errorf("ExtraParams[unstructured_extra] = %#v, want raw string fallback", req.ExtraParams["unstructured_extra"])
	}

	// chunking_strategy must be set exactly once, via its own dedicated
	// handling above the generic passthrough loop, not duplicated.
	if req.ExtraParams["chunking_strategy"] != "auto" {
		t.Errorf("ExtraParams[chunking_strategy] = %#v, want %q", req.ExtraParams["chunking_strategy"], "auto")
	}
}

func TestParseTranscriptionMultipartRequest_TypedFieldsNotShadowedByExtraParams(t *testing.T) {
	ctx := buildTranscriptionMultipartCtx(t, map[string][]string{
		"temperature":               {"0.3"},
		"timestamp_granularities[]": {"word", "segment"},
	})

	req := &openai.OpenAITranscriptionRequest{}
	if err := parseTranscriptionMultipartRequest(ctx, req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if req.Temperature == nil || *req.Temperature != 0.3 {
		t.Fatalf("Temperature = %v, want *0.3", req.Temperature)
	}
	if len(req.TimestampGranularities) != 2 || req.TimestampGranularities[0] != "word" || req.TimestampGranularities[1] != "segment" {
		t.Fatalf("TimestampGranularities = %v, want [word segment]", req.TimestampGranularities)
	}
	// These are known/typed fields now, so they must not also leak into
	// ExtraParams via the generic passthrough loop.
	if _, ok := req.ExtraParams["temperature"]; ok {
		t.Errorf("temperature leaked into ExtraParams: %#v", req.ExtraParams["temperature"])
	}
	if _, ok := req.ExtraParams["timestamp_granularities[]"]; ok {
		t.Errorf("timestamp_granularities[] leaked into ExtraParams: %#v", req.ExtraParams["timestamp_granularities[]"])
	}
}

// TestParseTranscriptionMultipartRequest_PreservesFilename covers issue #5670:
// the multipart part's filename must reach the parsed request, otherwise the
// provider re-derives it from magic bytes and mislabels non-sniffable
// containers (m4a/mp4/webm) as audio.mp3, which OpenAI rejects.
func TestParseTranscriptionMultipartRequest_PreservesFilename(t *testing.T) {
	ctx := buildTranscriptionMultipartCtx(t, nil)

	req := &openai.OpenAITranscriptionRequest{}
	if err := parseTranscriptionMultipartRequest(ctx, req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if req.Filename != "sample.mp3" {
		t.Errorf("Filename = %q, want %q (multipart part filename dropped)", req.Filename, "sample.mp3")
	}
}

// findOpenAIRoute returns the POST route registered at path under the given
// prefix, or nil when none is.
func findOpenAIRoute(prefix, path string) *RouteConfig {
	for _, route := range CreateOpenAIRouteConfigs(prefix, &mockHandlerStore{}) {
		if route.Path == path && route.Method == "POST" {
			rc := route
			return &rc
		}
	}
	return nil
}

// TestOpenAIDecisionsRouteRegisteredOnEveryPath pins that OpenAI's decisions
// route is served at both SDK paths, under /openai and under every SDK prefix
// that reuses the OpenAI routes, and that it attaches no large-payload hook,
// which would leave the questions unparsed.
func TestOpenAIDecisionsRouteRegisteredOnEveryPath(t *testing.T) {
	for _, prefix := range []string{"/openai", "/langchain", "/litellm", "/pydanticai"} {
		for _, path := range []string{"/v1/decisions", "/decisions"} {
			route := findOpenAIRoute(prefix, prefix+path)
			if route == nil {
				t.Errorf("POST %s%s not registered", prefix, path)
				continue
			}
			if got := route.GetHTTPRequestType(nil); got != schemas.DecisionRequest {
				t.Errorf("%s%s request type = %s, want %s", prefix, path, got, schemas.DecisionRequest)
			}
			if route.PreCallback != nil {
				t.Errorf("%s%s must not register a large-payload hook", prefix, path)
			}
		}
	}
}

// TestOpenAIDecisionsRouteConvertsRequest pins the route's request handling:
// an SDK body becomes the normalized request, questions keep their order and
// an unnamed question stays unnamed, a model without a prefix is left for
// routing to resolve, an unknown future field is marked to reach the provider
// wire, the prompt-cache key is a typed field rather than an extension, and
// fallbacks are kept for routing. The payload is synthetic.
func TestOpenAIDecisionsRouteConvertsRequest(t *testing.T) {
	route := findOpenAIRoute("/openai", "/openai/v1/decisions")
	if route == nil {
		t.Fatal("decisions route not registered")
	}

	incoming := route.GetRequestTypeInstance(context.Background())
	body := []byte(`{
		"model": "gpt-6-luna",
		"input": [{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Inspect the product in this photo."}, {"type": "input_image", "image_url": "https://example.com/product.png", "detail": "high"}]}],
		"questions": [
			{"type": "predicate", "name": "visible_damage", "instructions": "Is the product damaged?"},
			{"type": "score", "instructions": "How severe is the damage?", "levels": [{"label": "Cosmetic"}, {"label": "Blocked"}]}
		],
		"fallbacks": ["typesafe/jev-1.13.0"],
		"prompt_cache_key": "tenant-1",
		"future_option": {"mode": "strict"}
	}`)
	if err := parseJSONRequestBody(body, incoming); err != nil {
		t.Fatalf("parse: %v", err)
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	converted, err := route.RequestConverter(ctx, incoming)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	decision := converted.DecisionRequest
	if decision.Provider != "" || decision.Model != "gpt-6-luna" {
		t.Errorf("got provider %q model %q, want unresolved provider and gpt-6-luna", decision.Provider, decision.Model)
	}
	if decision.Input.NonTextPartType() != schemas.DecisionInputPartTypeImage {
		t.Error("input messages, with the image, were not kept")
	}
	if image := decision.Input.Messages[0].Content.Parts[1]; image.Detail == nil || *image.Detail != "high" {
		t.Errorf("the image detail level was not kept: %+v", image)
	}
	if len(decision.Questions) != 2 || *decision.Questions[0].Name != "visible_damage" || decision.Questions[1].Name != nil {
		t.Errorf("question order or the unnamed question was not kept: %+v", decision.Questions)
	}
	if _, ok := decision.ExtraParams["future_option"]; !ok {
		t.Error("unknown field was dropped instead of carried to the provider")
	}
	if passthrough, _ := ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams).(bool); !passthrough {
		t.Error("unknown fields present but passthrough not requested; they would be dropped on the wire")
	}
	if _, ok := decision.ExtraParams["prompt_cache_key"]; ok || decision.PromptCacheKey == nil || *decision.PromptCacheKey != "tenant-1" {
		t.Errorf("prompt_cache_key must be a typed field, got %v and extra params %v", decision.PromptCacheKey, decision.ExtraParams)
	}

	router := &GenericRouter{}
	if err := router.extractAndParseFallbacks(ctx, incoming, converted); err != nil {
		t.Fatalf("fallbacks: %v", err)
	}
	want := schemas.Fallback{Provider: schemas.Typesafe, Model: "jev-1.13.0"}
	if len(decision.Fallbacks) != 1 || decision.Fallbacks[0] != want {
		t.Errorf("fallbacks = %+v, want [%+v]", decision.Fallbacks, want)
	}
}

// TestOpenAIDecisionsRouteRejectsOtherShapes pins that the route speaks only
// OpenAI's body: a Typesafe-shaped body (questions keyed by name) does not
// decode, and a body without input or questions, with Typesafe's criteria on a
// question, or with a stray state next to input is a 400, so a stray state can
// never reach a Typesafe model as its state.
func TestOpenAIDecisionsRouteRejectsOtherShapes(t *testing.T) {
	route := findOpenAIRoute("/openai", "/openai/v1/decisions")
	if route == nil {
		t.Fatal("decisions route not registered")
	}
	typesafeShaped := route.GetRequestTypeInstance(context.Background())
	if err := parseJSONRequestBody([]byte(`{"model":"typesafe/jev-1.13.0","state":"s","questions":{"q":{"type":"noul"}}}`), typesafeShaped); err == nil {
		t.Error("a Typesafe-shaped body must not decode on the OpenAI route")
	}
	for _, body := range []string{
		`{"model":"gpt-6-luna","questions":[{"type":"predicate","instructions":"Q?"}]}`,
		`{"model":"gpt-6-luna","input":"text","questions":[]}`,
		`{"model":"typesafe/jev-1.13.0","input":"text","questions":[{"type":"predicate","instructions":"Q?","criteria":{"true":"yes"}}]}`,
		`{"model":"typesafe/jev-1.13.0","state":"stale","input":"text","questions":[{"type":"predicate","instructions":"Q?"}]}`,
	} {
		incoming := route.GetRequestTypeInstance(context.Background())
		if err := parseJSONRequestBody([]byte(body), incoming); err != nil {
			t.Fatalf("parse %s: %v", body, err)
		}
		if _, err := route.RequestConverter(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), incoming); err == nil {
			t.Errorf("expected rejection for %s", body)
		}
	}
}

// TestOpenAIDecisionsRouteResponses pins the route's response handling: the
// normalized response is rendered in OpenAI's shape whichever provider served
// it, so a change a plugin made is what the client receives, and the upstream
// body is relayed only when raw responses were asked for, including for a
// custom OpenAI-based provider. Rendered answers carry name null when their
// question had none, usage keeps OpenAI's names and token details, Bifrost's
// extra_fields come along as on the other OpenAI routes, and Laya's fields are
// kept. Errors pass through as on the other OpenAI routes. The
// payloads are synthetic.
func TestOpenAIDecisionsRouteResponses(t *testing.T) {
	route := findOpenAIRoute("/openai", "/openai/v1/decisions")
	if route == nil {
		t.Fatal("decisions route not registered")
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	render := func(ctx *schemas.BifrostContext, resp *schemas.BifrostDecisionResponse) map[string]any {
		t.Helper()
		out, err := route.DecisionResponseConverter(ctx, resp)
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		encoded, err := json.Marshal(out)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var wire map[string]any
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return wire
	}

	// OpenAI answered 0.99; a plugin changed the normalized answer to 0.01.
	served := &schemas.BifrostDecisionResponse{
		ID:      "dec_1",
		Model:   "gpt-6-luna",
		Answers: []schemas.DecisionAnswer{{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("q"), Probability: schemas.Ptr(0.01)}},
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 120, TotalTokens: 120,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 30}},
	}
	served.ExtraFields.Provider = schemas.OpenAI
	wire := render(ctx, served)
	if _, hasID := wire["id"]; hasID {
		t.Errorf("OpenAI's Decision object has no id, got %v", wire["id"])
	}
	if extra, _ := wire["extra_fields"].(map[string]any); extra["provider"] != "openai" {
		t.Errorf("extra_fields must come along as on the other OpenAI routes, got %v", wire["extra_fields"])
	}
	if got := wire["answers"].([]any)[0].(map[string]any)["probability"]; got != 0.01 {
		t.Errorf("the normalized answer must reach the client, got probability %v", got)
	}
	details, _ := wire["usage"].(map[string]any)["input_tokens_details"].(map[string]any)
	if details["cached_tokens"] != 30.0 {
		t.Errorf("cached input tokens must survive: %v", wire["usage"])
	}

	raw := json.RawMessage(`{"id":"dec_1","model":"gpt-6-luna","answers":[{"type":"predicate","name":"q","probability":0.99}],"future_field":true}`)
	served.ExtraFields.RawResponse = raw
	if out, err := route.DecisionResponseConverter(ctx, served); err != nil || string(out.(json.RawMessage)) != string(raw) {
		t.Errorf("raw response not relayed when asked for: %#v (%v)", out, err)
	}
	customCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	customCtx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.OpenAI)
	served.ExtraFields.Provider = "my-openai"
	if out, err := route.DecisionResponseConverter(customCtx, served); err != nil || string(out.(json.RawMessage)) != string(raw) {
		t.Errorf("custom OpenAI provider's raw response not relayed when asked for: %#v (%v)", out, err)
	}

	stateTokens, answerConfidence := 13, 0.97
	laya := &schemas.BifrostDecisionResponse{
		Model: "laya-rl-agent",
		Answers: []schemas.DecisionAnswer{
			{Type: schemas.DecisionTypeChoice, Name: schemas.Ptr("category"), Choice: &schemas.DecisionScalar{Str: schemas.Ptr("billing")}, AnswerConfidence: &answerConfidence},
			{Type: schemas.DecisionTypePredicate, Probability: schemas.Ptr(0.2)},
		},
		Usage:   &schemas.BifrostLLMUsage{PromptTokens: 39, TotalTokens: 39, StateTokens: &stateTokens},
		Routing: json.RawMessage(`{"model":"english"}`),
	}
	laya.ExtraFields.Provider = "laya"
	wire = render(ctx, laya)
	wantUsage := map[string]any{"input_tokens": 39.0, "output_tokens": 0.0, "total_tokens": 39.0, "state_tokens": 13.0}
	if got := wire["usage"]; !jsonEqual(got, wantUsage) {
		t.Errorf("usage = %v, want %v", got, wantUsage)
	}
	answers := wire["answers"].([]any)
	if len(answers) != 2 || answers[0].(map[string]any)["answer_confidence"] != 0.97 {
		t.Errorf("answers must keep their order and Laya's fields: %v", answers)
	}
	if name, named := answers[1].(map[string]any)["name"]; !named || name != nil {
		t.Errorf("an unnamed question's answer carries name null, as OpenAI's do: %v", answers[1])
	}
	if !jsonEqual(wire["routing"], map[string]any{"model": "english"}) {
		t.Errorf("routing = %v", wire["routing"])
	}

	bifrostErr := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "Invalid value for 'questions': expected an array."}}
	if got := route.ErrorConverter(ctx, bifrostErr); got != bifrostErr {
		t.Errorf("error must pass through as on the other OpenAI routes, got %#v", got)
	}
}

// jsonEqual reports whether two decoded JSON values are equal.
func jsonEqual(a, b any) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return bytes.Equal(left, right)
}

// speechTestAccount configures OpenAI and Azure providers whose endpoints point at a local
// upstream, so speech routes run end to end without a live key. The Azure-style deployments
// route always resolves to Azure, the plain speech route to the provider in the model prefix.
type speechTestAccount struct {
	baseURL string
}

func (a speechTestAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.OpenAI, schemas.Azure}, nil
}

func (a speechTestAccount) GetKeysForProvider(_ context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	key := schemas.Key{
		ID:     "speech-test-key-" + string(p),
		Value:  *schemas.NewSecretVar("sk-test-operator-key"),
		Models: schemas.WhiteList{"*"},
		Weight: 1.0,
	}
	switch p {
	case schemas.OpenAI:
	case schemas.Azure:
		key.AzureKeyConfig = &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(a.baseURL)}
	default:
		return nil, nil
	}
	return []schemas.Key{key}, nil
}

func (a speechTestAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if p != schemas.OpenAI && p != schemas.Azure {
		return nil, fmt.Errorf("unsupported provider %s", p)
	}
	nc := schemas.DefaultNetworkConfig
	if p == schemas.OpenAI {
		nc.BaseURL = a.baseURL
	}
	return &schemas.ProviderConfig{
		NetworkConfig:            nc,
		ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize,
	}, nil
}

// GetConfiguredMCPClients lists no MCP clients: this account configures none.
func (a speechTestAccount) GetConfiguredMCPClients() ([]string, error) {
	return nil, nil
}

// GetConfigForMCPClient finds no MCP client: this account configures none.
func (a speechTestAccount) GetConfigForMCPClient(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfigForMCPClientByName finds no MCP client: this account configures none.
func (a speechTestAccount) GetConfigForMCPClientByName(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfiguredRelays lists no relays: this account configures none.
func (a speechTestAccount) GetConfiguredRelays() ([]string, error) {
	return nil, nil
}

// GetConfigForRelay finds no relay: this account configures none.
func (a speechTestAccount) GetConfigForRelay(string) (*schemas.RelayConfig, error) {
	return nil, nil
}

// GetConfiguredAgents serves no agent registrations.
func (a speechTestAccount) GetConfiguredAgents() ([]string, error) {
	return nil, nil
}

// GetConfigForAgent serves no agent registration.
func (a speechTestAccount) GetConfigForAgent(string) (*schemas.AgentRegistration, error) {
	return nil, nil
}

// TestOpenAISpeechRoutesReturnRawAudio pins that every OpenAI-integration speech route
// answers with the audio bytes, as the OpenAI and Azure OpenAI SDKs expect. The Azure-style
// /openai/deployments/{deployment}/audio/speech route used to serialize the whole
// BifrostSpeechResponse as JSON ({"audio":"<base64>"}) instead.
func TestOpenAISpeechRoutesReturnRawAudio(t *testing.T) {
	audio := []byte("ID3\x04\x00fake-mp3-frames")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(audio)
	}))
	defer upstream.Close()

	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: speechTestAccount{baseURL: upstream.URL},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	r := router.New()
	identity := func(next fasthttp.RequestHandler) fasthttp.RequestHandler { return next }
	NewOpenAIRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, identity)

	for _, uri := range []string{
		"/openai/v1/audio/speech",
		"/openai/openai/deployments/gpt-4o-mini-tts/audio/speech?api-version=2025-04-01-preview",
	} {
		t.Run(uri, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI(uri)
			ctx.Request.Header.SetContentType("application/json")
			ctx.Request.SetBodyString(`{"model":"openai/gpt-4o-mini-tts","input":"Hello from the harness.","voice":"alloy"}`)

			r.Handler(&ctx)

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
			require.Contains(t, string(ctx.Response.Header.ContentType()), "audio/", "body: %.200s", ctx.Response.Body())
			require.Equal(t, audio, ctx.Response.Body())
		})
	}
}

// TestOpenAIChatRoutesPropagateFastAPIDetailError verifies that flat FastAPI
// {"detail": "..."} error bodies from an OpenAI-compatible upstream survive end-to-end
// HTTP error handling instead of degrading to "provider API error (status 400)".
func TestOpenAIChatRoutesPropagateFastAPIDetailError(t *testing.T) {
	const upstreamDetail = `Error: 400 - Bad Request - {"object":"error","message":"The input exceeds context length.","type":"BadRequestError","code":400}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"detail": upstreamDetail})
	}))
	defer upstream.Close()

	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: speechTestAccount{baseURL: upstream.URL},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	r := router.New()
	identity := func(next fasthttp.RequestHandler) fasthttp.RequestHandler { return next }
	NewOpenAIRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, identity)

	var ctx fasthttp.RequestCtx
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/openai/v1/chat/completions")
	ctx.Request.Header.SetContentType("application/json")
	ctx.Request.SetBodyString(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)

	r.Handler(&ctx)

	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
	var respBody struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &respBody), "body: %s", ctx.Response.Body())
	require.Equal(t, upstreamDetail, respBody.Error.Message)
}

// fileUploadUpstream is a fake OpenAI/Azure Files API that streams the uploaded file into a hash,
// so the upstream itself allocates almost nothing and does not distort allocation counts.
type fileUploadUpstream struct {
	mu            sync.Mutex
	path          string
	contentLength int64
	fields        map[string]string
	fieldTypes    map[string]string // Content-Type of each part without a filename
	filename      string
	fileSize      int64
	fileSum       [sha256.Size]byte
}

func (u *fileUploadUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.path = r.URL.Path
	u.contentLength = r.ContentLength
	u.fields = map[string]string{}
	u.fieldTypes = map[string]string{}
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if part.FileName() == "" {
			v, _ := io.ReadAll(part)
			u.fields[part.FormName()] = string(v)
			u.fieldTypes[part.FormName()] = part.Header.Get("Content-Type")
			continue
		}
		h := sha256.New()
		u.filename = part.FileName()
		u.fileSize, _ = io.Copy(h, part)
		copy(u.fileSum[:], h.Sum(nil))
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":"file-abc","object":"file","bytes":%d,"created_at":1,"filename":%q,"purpose":"batch","status":"processed"}`, u.fileSize, u.filename)
}

// fileUploadTestAccount is speechTestAccount with its keys enabled for the batch and files APIs.
type fileUploadTestAccount struct {
	speechTestAccount
}

func (a fileUploadTestAccount) GetKeysForProvider(ctx context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	keys, err := a.speechTestAccount.GetKeysForProvider(ctx, p)
	for i := range keys {
		keys[i].UseForBatchAPI = schemas.Ptr(true)
	}
	return keys, err
}

// TestOpenAIFileUploadRouteStreamsFile pins the Files API upload path for OpenAI and Azure: the
// upstream receives the exact file and form fields with a Content-Length, and the gateway never
// holds the file in memory. A 17 MB upload (over fasthttp's 16 MB in-memory limit, so the server
// keeps it in a temp file) must allocate less than the file's size end to end. Before the fix
// the route read the file into a []byte and the provider rebuilt the multipart body in a buffer
// and copied it into the request, allocating ~5x the file.
func TestOpenAIFileUploadRouteStreamsFile(t *testing.T) {
	const fileSize = 17 << 20
	file := bytes.Repeat([]byte(`{"custom_id":"r","method":"POST"}`+"\n"), fileSize/34+1)[:fileSize]
	wantSum := sha256.Sum256(file)

	upstream := &fileUploadUpstream{}
	server := httptest.NewServer(upstream)
	defer server.Close()
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: fileUploadTestAccount{speechTestAccount{baseURL: server.URL}},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()
	r := router.New()
	identity := func(next fasthttp.RequestHandler) fasthttp.RequestHandler { return next }
	NewOpenAIRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, identity)

	for _, tc := range []struct {
		provider   string
		fields     map[string]string
		wantPath   string
		wantFields map[string]string
	}{
		{
			provider:   "openai",
			fields:     map[string]string{"purpose": "batch", "expires_after[anchor]": "created_at", "expires_after[seconds]": "3600"},
			wantPath:   "/v1/files",
			wantFields: map[string]string{"purpose": "batch", "expires_after[anchor]": "created_at", "expires_after[seconds]": "3600"},
		},
		{
			provider:   "azure",
			fields:     map[string]string{"purpose": "batch", "provider": "azure"},
			wantPath:   "/openai/v1/files",
			wantFields: map[string]string{"purpose": "batch"},
		},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			for k, v := range tc.fields {
				require.NoError(t, w.WriteField(k, v))
			}
			part, err := w.CreateFormFile("file", "batch.jsonl")
			require.NoError(t, err)
			_, err = part.Write(file)
			require.NoError(t, err)
			require.NoError(t, w.Close())
			raw := append([]byte(fmt.Sprintf("POST /openai/files HTTP/1.1\r\nHost: bifrost\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n", w.FormDataContentType(), body.Len())), body.Bytes()...)
			body.Reset()

			// Read the request the way the server does: the form is parsed while reading
			// and the file lands in a temp file.
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&fasthttp.Request{}, nil, nil)
			require.NoError(t, ctx.Request.Read(bufio.NewReader(bytes.NewReader(raw))))
			raw = nil
			defer ctx.Request.Reset()

			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			r.Handler(ctx)
			runtime.ReadMemStats(&after)

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
			assert.Equal(t, "file-abc", gjson.GetBytes(ctx.Response.Body(), "id").String())
			upstream.mu.Lock()
			defer upstream.mu.Unlock()
			assert.Equal(t, tc.wantPath, upstream.path)
			assert.Greater(t, upstream.contentLength, int64(fileSize), "upstream must get a Content-Length, not a chunked body")
			for k, v := range tc.wantFields {
				assert.Equal(t, v, upstream.fields[k], "form field %s", k)
			}
			assert.Equal(t, "batch.jsonl", upstream.filename)
			assert.Equal(t, int64(fileSize), upstream.fileSize)
			assert.Equal(t, wantSum, upstream.fileSum, "upstream file content differs from the upload")
			allocated := after.TotalAlloc - before.TotalAlloc
			t.Logf("%d-byte upload allocated %d bytes in the gateway", fileSize, allocated)
			assert.Less(t, allocated, uint64(fileSize), "a %d-byte upload allocated %d bytes in the gateway; the file must be streamed, not held in memory", fileSize, allocated)
		})
	}
}

// TestOpenAISpeechRoutesCarryVertexChirp pins that every SDK prefix reusing the OpenAI speech route
// hands a Chirp 3 HD request to the Vertex provider with its voice, format and speed intact.
func TestOpenAISpeechRoutesCarryVertexChirp(t *testing.T) {
	for _, prefix := range []string{"/openai", "/litellm", "/langchain", "/pydanticai"} {
		for _, path := range []string{"/v1/audio/speech", "/audio/speech"} {
			t.Run(prefix+path, func(t *testing.T) {
				route := findOpenAIRoute(prefix, prefix+path)
				require.NotNil(t, route, "POST %s%s not registered", prefix, path)

				req := &openai.OpenAISpeechRequest{}
				require.NoError(t, json.Unmarshal([]byte(`{"model":"vertex/chirp-3-hd","input":"नमस्ते","voice":"hi-IN-Chirp3-HD-Erinome","response_format":"wav","speed":1.2}`), req))
				converted, err := route.RequestConverter(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
				require.NoError(t, err)
				require.NotNil(t, converted.SpeechRequest)
				assert.Equal(t, schemas.Vertex, converted.SpeechRequest.Provider)
				assert.Equal(t, "chirp-3-hd", converted.SpeechRequest.Model)

				request, err := vertex.ToVertexSpeechRequest(converted.SpeechRequest)
				require.NoError(t, err)
				assert.Equal(t, "hi-IN", request.Voice.LanguageCode)
				assert.Equal(t, "hi-IN-Chirp3-HD-Erinome", request.Voice.Name)
				assert.Equal(t, "LINEAR16", request.AudioConfig.AudioEncoding)
				require.NotNil(t, request.AudioConfig.SpeakingRate)
				assert.Equal(t, 1.2, *request.AudioConfig.SpeakingRate)
			})
		}
	}
}

// azureDataSourcesJSON is an Azure "On Your Data" data_sources value, the
// extension the Azure OpenAI SDK sends at the top level of a chat body.
const azureDataSourcesJSON = `[{"type":"azure_search","parameters":{"endpoint":"https://unreachable.search.windows.net","index_name":"idx","authentication":{"type":"api_key","key":"k"}}}]`

// chatUpstream records the last chat body the provider sent and answers it,
// as SSE when the body asked to stream.
type chatUpstream struct {
	mu    sync.Mutex
	path  string
	query string
	body  []byte
}

func (u *chatUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.path, u.query, u.body = r.URL.Path, r.URL.RawQuery, body
	u.mu.Unlock()
	var probe struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &probe)
	if probe.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
}

func (u *chatUpstream) last() (string, []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.path, u.body
}

// TestAzureDeploymentChatForwardsUnknownTopLevelFields pins that the Azure
// OpenAI SDK route /openai/deployments/{deployment}/chat/completions forwards
// top-level fields Bifrost does not model, such as On Your Data data_sources,
// to the Azure deployment, unary and streaming. They used to be dropped at
// decode, so Azure answered 200 for a body it should have rejected. The plain
// chat routes and a provider-prefixed deployment path keep dropping them.
func TestAzureDeploymentChatForwardsUnknownTopLevelFields(t *testing.T) {
	upstream := &chatUpstream{}
	server := httptest.NewServer(upstream)
	defer server.Close()

	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: speechTestAccount{baseURL: server.URL},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	r := router.New()
	identity := func(next fasthttp.RequestHandler) fasthttp.RequestHandler { return next }
	NewOpenAIRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, identity)

	const deploymentURI = "/openai/openai/deployments/gpt-4o/chat/completions?api-version=2024-10-21"
	cases := []struct {
		name        string
		uri         string
		body        string
		headers     map[string]string
		wantPath    string
		wantQuery   string
		wantFields  map[string]string
		wantMissing []string
	}{
		{
			name:       "azure deployment unary",
			uri:        deploymentURI,
			body:       `{"messages":[{"role":"user","content":"hi"}],"temperature":0.2,"data_sources":` + azureDataSourcesJSON + `,"x_future_field":{"a":1}}`,
			wantPath:   "/openai/deployments/gpt-4o/chat/completions",
			wantQuery:  "api-version=2024-10-21", // the caller's version, not Bifrost's default
			wantFields: map[string]string{"data_sources": azureDataSourcesJSON, "x_future_field": `{"a":1}`, "temperature": "0.2"},
		},
		{
			name:       "azure deployment stream",
			uri:        deploymentURI,
			body:       `{"messages":[{"role":"user","content":"hi"}],"stream":true,"data_sources":` + azureDataSourcesJSON + `}`,
			wantPath:   "/openai/deployments/gpt-4o/chat/completions",
			wantQuery:  "api-version=2024-10-21", // the caller's version, not Bifrost's default
			wantFields: map[string]string{"data_sources": azureDataSourcesJSON, "stream": "true"},
		},
		{
			name:        "azure deployment nested extra_params wins on conflict",
			uri:         deploymentURI,
			body:        `{"messages":[{"role":"user","content":"hi"}],"data_sources":` + azureDataSourcesJSON + `,"x_dup":"top","extra_params":{"x_dup":"nested"}}`,
			headers:     map[string]string{"x-bf-passthrough-extra-params": "true"},
			wantPath:    "/openai/deployments/gpt-4o/chat/completions",
			wantQuery:   "api-version=2024-10-21", // the caller's version, not Bifrost's default
			wantFields:  map[string]string{"data_sources": azureDataSourcesJSON, "x_dup": `"nested"`},
			wantMissing: []string{"extra_params"},
		},
		{
			name:        "azure deployment without unknown fields",
			uri:         deploymentURI,
			body:        `{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low","fallbacks":["openai/gpt-4o"]}`,
			wantPath:    "/openai/v1/chat/completions",
			wantMissing: []string{"fallbacks", "extra_params"},
		},
		{
			name:        "plain chat route keeps dropping unknown fields",
			uri:         "/openai/v1/chat/completions",
			body:        `{"model":"azure/gpt-4o","messages":[{"role":"user","content":"hi"}],"data_sources":` + azureDataSourcesJSON + `}`,
			wantPath:    "/openai/v1/chat/completions",
			wantMissing: []string{"data_sources"},
		},
		{
			name:        "provider-prefixed deployment path does not forward Azure fields",
			uri:         "/openai/openai/deployments/openai/gpt-4o/chat/completions?api-version=2024-10-21",
			body:        `{"messages":[{"role":"user","content":"hi"}],"data_sources":` + azureDataSourcesJSON + `}`,
			wantPath:    "/v1/chat/completions",
			wantMissing: []string{"data_sources"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI(tc.uri)
			ctx.Request.Header.SetContentType("application/json")
			for k, v := range tc.headers {
				ctx.Request.Header.Set(k, v)
			}
			ctx.Request.SetBodyString(tc.body)

			r.Handler(&ctx)
			respBody := string(ctx.Response.Body())
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body: %s", respBody)

			path, sent := upstream.last()
			require.Equal(t, tc.wantPath, path, "upstream body: %s", sent)
			if tc.wantQuery != "" {
				upstream.mu.Lock()
				query := upstream.query
				upstream.mu.Unlock()
				require.Equal(t, tc.wantQuery, query, "upstream query for %s", tc.uri)
			}
			for field, want := range tc.wantFields {
				got := gjson.GetBytes(sent, field)
				require.True(t, got.Exists(), "%s missing from the provider body: %s", field, sent)
				require.JSONEq(t, want, got.Raw, "%s in provider body: %s", field, sent)
			}
			for _, field := range tc.wantMissing {
				require.False(t, gjson.GetBytes(sent, field).Exists(), "%s must not reach the provider: %s", field, sent)
			}
		})
	}
}

// BenchmarkAzureEndpointPreHookChat measures the Azure deployments pre-hook on
// a chat body with no unknown fields (the common case) and with data_sources.
func BenchmarkAzureEndpointPreHookChat(b *testing.B) {
	hook := AzureEndpointPreHook(&mockHandlerStore{})
	bodies := map[string]string{
		"known-only":   `{"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}],"temperature":0.2,"max_tokens":64,"stream":true,"stream_options":{"include_usage":true}}`,
		"data-sources": `{"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}],"temperature":0.2,"max_tokens":64,"data_sources":` + azureDataSourcesJSON + `}`,
	}
	for _, name := range []string{"known-only", "data-sources"} {
		body := []byte(bodies[name])
		b.Run(name, func(b *testing.B) {
			var ctx fasthttp.RequestCtx
			// The Azure SDK always sends api-version on this route.
			ctx.Request.SetRequestURI("/openai/deployments/gpt-4o/chat/completions?api-version=2024-10-21")
			ctx.Request.SetBody(body)
			ctx.SetUserValue("deploymentPath", "gpt-4o/chat/completions")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				req := &openai.OpenAIChatRequest{}
				if err := hook(&ctx, bctx, req); err != nil {
					b.Fatal(err)
				}
				bctx.Cancel()
			}
		})
	}
}

// A request Bifrost converted to another API (chat served through Responses, text
// through chat, Responses through chat) carries that API's raw upstream bytes. The
// OpenAI raw passthrough must not echo them: a chat client reading
// {"type":"response.created",...} on a chat stream fails its schema check. Every
// chat, text and Responses converter on every OpenAI route is checked, unary and
// streaming, plus the unconverted control that must still pass raw bytes through.
func TestOpenAIRawPassthroughSkipsConvertedRequests(t *testing.T) {
	foreignRaw := `{"type":"response.created","response":{"id":"resp_1","object":"response"}}`
	extra := func(converted schemas.RequestType) schemas.BifrostResponseExtraFields {
		return schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI, RawResponse: foreignRaw, ConvertedRequestType: converted}
	}
	checked := 0
	for _, prefix := range []string{"", "/openai"} {
		for _, route := range CreateOpenAIRouteConfigs(prefix, &mockHandlerStore{}) {
			for _, converted := range []schemas.RequestType{schemas.ResponsesRequest, ""} {
				name := route.Path + "/converted=" + string(converted)
				wantRaw := converted == ""
				check := func(kind string, got interface{}) {
					t.Helper()
					checked++
					if wantRaw {
						require.Equal(t, foreignRaw, got, "%s %s: unconverted response must pass raw bytes through", name, kind)
					} else {
						require.NotEqual(t, foreignRaw, got, "%s %s: converted response echoed the other API's raw bytes", name, kind)
					}
				}
				if route.ChatResponseConverter != nil {
					got, err := route.ChatResponseConverter(nil, &schemas.BifrostChatResponse{ExtraFields: extra(converted)})
					require.NoError(t, err)
					check("chat", got)
				}
				if route.TextResponseConverter != nil {
					got, err := route.TextResponseConverter(nil, &schemas.BifrostTextCompletionResponse{ExtraFields: extra(converted)})
					require.NoError(t, err)
					check("text", got)
				}
				if route.ResponsesResponseConverter != nil {
					got, err := route.ResponsesResponseConverter(nil, &schemas.BifrostResponsesResponse{ExtraFields: extra(converted)})
					require.NoError(t, err)
					check("responses", got)
				}
				if sc := route.StreamConfig; sc != nil {
					if sc.ChatStreamResponseConverter != nil {
						_, got, err := sc.ChatStreamResponseConverter(nil, &schemas.BifrostChatResponse{ExtraFields: extra(converted)})
						require.NoError(t, err)
						check("chat stream", got)
					}
					if sc.TextStreamResponseConverter != nil {
						_, got, err := sc.TextStreamResponseConverter(nil, &schemas.BifrostTextCompletionResponse{ExtraFields: extra(converted)})
						require.NoError(t, err)
						check("text stream", got)
					}
					if sc.ResponsesStreamResponseConverter != nil {
						_, got, err := sc.ResponsesStreamResponseConverter(nil, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCreated, ExtraFields: extra(converted)})
						require.NoError(t, err)
						check("responses stream", got)
					}
				}
			}
		}
	}
	require.Positive(t, checked, "no OpenAI chat/text/responses converters found")
}

// TestOpenAIChatMessageRoleValidation verifies OpenAI-compatible chat and Azure deployment routes
// reject empty roles with indexed JSON errors before conversion, in both stream modes.
func TestOpenAIChatMessageRoleValidation(t *testing.T) {
	for _, prefix := range []string{"/openai", "/langchain", "/litellm", "/pydanticai", "/azure"} {
		for _, path := range []string{"/v1/chat/completions", "/chat/completions", "/openai/deployments/{deploymentPath:*}"} {
			// The Azure resource mount only exposes deployment-style paths.
			if prefix == "/azure" && !strings.Contains(path, "deployments") {
				continue
			}
			route := findOpenAIRoute(prefix, prefix+path)
			require.NotNil(t, route)
			for _, stream := range []bool{false, true} {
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
					t.Run(fmt.Sprintf("%s%s/%s/stream=%t", prefix, path, tc.name, stream), func(t *testing.T) {
						var ctx fasthttp.RequestCtx
						body := []byte(fmt.Sprintf(`{"model":"ollama/gemma4:e4b","stream":%t,"messages":%s}`, stream, tc.messages))
						req := &openai.OpenAIChatRequest{}
						require.NoError(t, parseJSONRequestBody(body, req))
						bctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
						handled := false
						var err error
						if route.ShortCircuit != nil {
							handled, err = route.ShortCircuit(&ctx, bctx, req)
						}
						require.NoError(t, err)
						require.True(t, handled, "invalid message must be refused before conversion/provider dispatch")
						require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
						require.Equal(t, "application/json", string(ctx.Response.Header.ContentType()))
						require.Equal(t, "invalid_request_error", gjson.GetBytes(ctx.Response.Body(), "error.type").String())
						require.Equal(t, fmt.Sprintf("messages[%d].role is required", tc.index), gjson.GetBytes(ctx.Response.Body(), "error.message").String())
					})
				}
			}
		}
	}
}

// TestOpenAIChatMessageRoleValidationPreservesOtherRequests verifies role validation leaves
// nonempty roles, unparsed large payloads, and non-chat requests untouched.
func TestOpenAIChatMessageRoleValidationPreservesOtherRequests(t *testing.T) {
	route := findOpenAIRoute("/openai", "/openai/openai/deployments/{deploymentPath:*}")
	for _, tc := range []struct {
		name  string
		req   any
		large bool
	}{
		{"nonempty roles", &openai.OpenAIChatRequest{Messages: []openai.OpenAIMessage{{Role: "system"}, {Role: "developer"}, {Role: "user"}, {Role: "assistant"}, {Role: "tool"}, {Role: "custom"}}}, false},
		{"large payload without parsed messages", &openai.OpenAIChatRequest{}, true},
		{"responses", &openai.OpenAIResponsesRequest{}, false},
		{"embeddings", &openai.OpenAIEmbeddingRequest{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			bctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			if tc.large {
				bctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
			}
			if route.ShortCircuit != nil {
				handled, err := route.ShortCircuit(&ctx, bctx, tc.req)
				require.NoError(t, err)
				require.False(t, handled)
			}
			require.Empty(t, ctx.Response.Body())
		})
	}
}

// BenchmarkOpenAIChatRequestPreparation measures decoding, pre-callback, role validation, and
// conversion costs for increasing message counts, after warming the decoder and converter.
func BenchmarkOpenAIChatRequestPreparation(b *testing.B) {
	route := findOpenAIRoute("/openai", "/openai/v1/chat/completions")
	for _, count := range []int{1, 16, 128} {
		b.Run(fmt.Sprintf("messages=%d", count), func(b *testing.B) {
			message := `{"role":"user","content":"hello"}`
			body := []byte(`{"model":"openai/gpt-4o-mini","messages":[` + strings.TrimSuffix(strings.Repeat(message+",", count), ",") + `]}`)
			var ctx fasthttp.RequestCtx
			bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			// Warm Sonic's decoder before measuring request processing.
			warm := &openai.OpenAIChatRequest{}
			if err := parseJSONRequestBody(body, warm); err != nil {
				b.Fatal(err)
			}
			if _, err := route.RequestConverter(bctx, warm); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				req := &openai.OpenAIChatRequest{}
				if err := parseJSONRequestBody(body, req); err != nil {
					b.Fatal(err)
				}
				if err := route.PreCallback(&ctx, bctx, req); err != nil {
					b.Fatal(err)
				}
				if route.ShortCircuit != nil {
					handled, err := route.ShortCircuit(&ctx, bctx, req)
					if err != nil || handled {
						b.Fatalf("handled=%t err=%v", handled, err)
					}
				}
				if _, err := route.RequestConverter(bctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkOpenAIChatMessageRoleValidation isolates the validation hook cost for already-decoded
// valid requests as message counts grow, reporting time and allocations.
func BenchmarkOpenAIChatMessageRoleValidation(b *testing.B) {
	route := findOpenAIRoute("/openai", "/openai/v1/chat/completions")
	for _, count := range []int{1, 16, 128} {
		b.Run(fmt.Sprintf("messages=%d", count), func(b *testing.B) {
			req := &openai.OpenAIChatRequest{Messages: make([]openai.OpenAIMessage, count)}
			for i := range req.Messages {
				req.Messages[i].Role = schemas.ChatMessageRoleUser
			}
			var ctx fasthttp.RequestCtx
			bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			b.ReportAllocs()
			for b.Loop() {
				if route.ShortCircuit != nil {
					handled, err := route.ShortCircuit(&ctx, bctx, req)
					if err != nil || handled {
						b.Fatalf("handled=%t err=%v", handled, err)
					}
				}
			}
		})
	}
}

// assertRawPaths checks that each path in redacted carries the replacement instead of the literal, and that each path
// in untouched still holds its original value. Payloads here are synthetic.
func assertRawPaths(t *testing.T, got []byte, redacted []string, untouched map[string]string) {
	t.Helper()
	for _, path := range redacted {
		value := gjson.GetBytes(got, path).String()
		require.NotContains(t, value, "alice@example.com", "%s must be redacted", path)
		require.Contains(t, value, "[EMAIL]", "%s must carry the replacement", path)
	}
	for path, want := range untouched {
		require.Equal(t, want, gjson.GetBytes(got, path).String(), "%s must stay untouched", path)
	}
}

// TestRewriteOpenAIChatRawRequestBodyRedactsOnlyContentFields verifies passthrough chat redaction covers message text,
// refusal parts, and tool-call arguments, and leaves names, images, tool definitions, metadata, and unknown fields alone.
func TestRewriteOpenAIChatRawRequestBodyRedactsOnlyContentFields(t *testing.T) {
	rawBody := []byte(`{
		"model":"gpt-4o",
		"messages":[
			{"role":"system","content":"system alice@example.com"},
			{"role":"user","name":"alice@example.com","content":[
				{"type":"text","text":"first alice@example.com"},
				{"type":"image_url","image_url":{"url":"https://example.com/alice@example.com.png"}}
			]},
			{"role":"assistant","content":[{"type":"refusal","refusal":"refused alice@example.com"}],
			 "tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"email\":\"alice@example.com\"}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"tool alice@example.com"}
		],
		"tools":[{"type":"function","function":{"name":"lookup","description":"alice@example.com"}}],
		"metadata":{"user":"alice@example.com"},
		"future_field":{"note":"alice@example.com"}
	}`)

	got, err := openAIRawRequestBodyRewriter(schemas.ChatCompletionRequest)(rawBody, map[string]string{"alice@example.com": "[EMAIL]"})
	require.NoError(t, err)
	assertRawPaths(t, got,
		[]string{
			"messages.0.content",
			"messages.1.content.0.text",
			"messages.2.content.0.refusal",
			"messages.2.tool_calls.0.function.arguments",
			"messages.3.content",
		},
		map[string]string{
			"messages.1.name":                    "alice@example.com",
			"messages.1.content.1.image_url.url": "https://example.com/alice@example.com.png",
			"tools.0.function.description":       "alice@example.com",
			"metadata.user":                      "alice@example.com",
			"future_field.note":                  "alice@example.com",
		},
	)
}

// TestRewriteOpenAIResponsesRawRequestBodyRedactsOnlyContentFields verifies passthrough Responses redaction (the Codex
// shape) covers instructions, message parts, tool-call arguments, custom-tool input, and tool outputs, and leaves
// reasoning, item IDs, tool definitions, and unknown future items alone.
func TestRewriteOpenAIResponsesRawRequestBodyRedactsOnlyContentFields(t *testing.T) {
	rawBody := []byte(`{
		"model":"gpt-5",
		"instructions":"instructions alice@example.com",
		"input":[
			{"role":"user","content":"first alice@example.com"},
			{"type":"message","role":"user","content":[
				{"type":"input_text","text":"second alice@example.com"},
				{"type":"input_image","image_url":"https://example.com/alice@example.com.png"}
			]},
			{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"plan alice@example.com"}],"encrypted_content":"alice@example.com"},
			{"type":"message","role":"assistant","id":"alice@example.com","content":[
				{"type":"output_text","text":"answer alice@example.com"},
				{"type":"refusal","refusal":"refused alice@example.com"}
			]},
			{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"email\":\"alice@example.com\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"result alice@example.com"},
			{"type":"custom_tool_call","call_id":"call_2","name":"shell","input":"grep alice@example.com"},
			{"type":"custom_tool_call_output","call_id":"call_2","output":[{"type":"input_text","text":"match alice@example.com"}]},
			{"type":"future_item","text":"alice@example.com"}
		],
		"tools":[{"type":"function","name":"lookup","description":"alice@example.com"}]
	}`)

	got, err := openAIRawRequestBodyRewriter(schemas.ResponsesRequest)(rawBody, map[string]string{"alice@example.com": "[EMAIL]"})
	require.NoError(t, err)
	assertRawPaths(t, got,
		[]string{
			"instructions",
			"input.0.content",
			"input.1.content.0.text",
			"input.3.content.0.text",
			"input.3.content.1.refusal",
			"input.4.arguments",
			"input.5.output",
			"input.6.input",
			"input.7.output.0.text",
		},
		map[string]string{
			"input.1.content.1.image_url": "https://example.com/alice@example.com.png",
			"input.2.summary.0.text":      "plan alice@example.com",
			"input.2.encrypted_content":   "alice@example.com",
			"input.3.id":                  "alice@example.com",
			"input.8.text":                "alice@example.com",
			"tools.0.description":         "alice@example.com",
		},
	)

	got, err = openAIRawRequestBodyRewriter(schemas.ResponsesRequest)([]byte(`{"model":"gpt-5","input":"say alice@example.com"}`), map[string]string{"alice@example.com": "[EMAIL]"})
	require.NoError(t, err)
	assertRawPaths(t, got, []string{"input"}, nil)
}

// TestRewriteOpenAICompactionRawRequestBody verifies a compaction body is rewritten with the Responses field rules: its
// instructions and input text change, while compaction items and fields outside those rules stay as sent.
func TestRewriteOpenAICompactionRawRequestBody(t *testing.T) {
	rawBody := []byte(`{"model":"gpt-5","instructions":"be brief alice@example.com","previous_response_id":"resp_1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi alice@example.com"}]},{"type":"compaction","encrypted_content":"alice@example.com"}],"future_field":{"note":"alice@example.com"}}`)

	got, err := openAIRawRequestBodyRewriter(schemas.CompactionRequest)(rawBody, map[string]string{"alice@example.com": "[EMAIL]"})

	require.NoError(t, err)
	assertRawPaths(t, got,
		[]string{"instructions", "input.0.content.0.text"},
		map[string]string{"input.1.encrypted_content": "alice@example.com", "future_field.note": "alice@example.com"},
	)
}

// TestRewriteOpenAIFlatRawRequestBodies verifies the legacy completions prompt (string or string array, skipping token
// arrays), speech input and instructions, and the image prompt are rewritten, and that kinds with no JSON text, such as
// multipart uploads and embeddings, get no rewriter.
func TestRewriteOpenAIFlatRawRequestBodies(t *testing.T) {
	replacements := map[string]string{"alice@example.com": "[EMAIL]"}
	cases := []struct {
		name        string
		requestType schemas.RequestType
		body        string
		redacted    []string
		untouched   map[string]string
	}{
		{"text prompt", schemas.TextCompletionRequest, `{"model":"m","prompt":"hi alice@example.com"}`, []string{"prompt"}, nil},
		{"text prompt array", schemas.TextCompletionRequest, `{"model":"m","prompt":["a alice@example.com",[1,2],"b alice@example.com"]}`, []string{"prompt.0", "prompt.2"}, map[string]string{"prompt.1": "[1,2]"}},
		{"speech", schemas.SpeechRequest, `{"model":"m","input":"say alice@example.com","instructions":"calm alice@example.com","voice":"alice@example.com"}`, []string{"input", "instructions"}, map[string]string{"voice": "alice@example.com"}},
		{"image generation", schemas.ImageGenerationRequest, `{"model":"m","prompt":"draw alice@example.com","user":"alice@example.com"}`, []string{"prompt"}, map[string]string{"user": "alice@example.com"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := openAIRawRequestBodyRewriter(tc.requestType)([]byte(tc.body), replacements)
			require.NoError(t, err)
			assertRawPaths(t, got, tc.redacted, tc.untouched)
		})
	}

	for _, requestType := range []schemas.RequestType{schemas.TranscriptionRequest, schemas.ImageEditRequest, schemas.EmbeddingRequest, ""} {
		require.Nil(t, openAIRawRequestBodyRewriter(requestType), "%q has no JSON text to rewrite", requestType)
	}
}

// TestRewriteOpenAIRawRequestBodyRejectsUnmappedLiteral verifies a value found only outside the mutable fields fails the
// rewrite, so the caller refuses the request instead of forwarding the original bytes.
func TestRewriteOpenAIRawRequestBodyRejectsUnmappedLiteral(t *testing.T) {
	_, err := openAIRawRequestBodyRewriter(schemas.ChatCompletionRequest)(
		[]byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}],"metadata":{"user":"alice@example.com"}}`),
		map[string]string{"alice@example.com": "[EMAIL]"},
	)
	require.Error(t, err)
}

// TestOpenAISpeechRoutesCarryVertexGeminiTTS pins that every SDK prefix reusing the OpenAI speech route
// hands a Gemini TTS request for Vertex to the provider with its voice and wav format intact.
func TestOpenAISpeechRoutesCarryVertexGeminiTTS(t *testing.T) {
	for _, prefix := range []string{"/openai", "/litellm", "/langchain", "/pydanticai"} {
		for _, path := range []string{"/v1/audio/speech", "/audio/speech"} {
			t.Run(prefix+path, func(t *testing.T) {
				route := findOpenAIRoute(prefix, prefix+path)
				require.NotNil(t, route, "POST %s%s not registered", prefix, path)

				req := &openai.OpenAISpeechRequest{}
				require.NoError(t, json.Unmarshal([]byte(`{"model":"vertex/gemini-2.5-flash-tts","input":"hello","voice":"Kore","response_format":"wav"}`), req))
				converted, err := route.RequestConverter(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
				require.NoError(t, err)
				require.NotNil(t, converted.SpeechRequest)
				assert.Equal(t, schemas.Vertex, converted.SpeechRequest.Provider)
				assert.Equal(t, "gemini-2.5-flash-tts", converted.SpeechRequest.Model)
				assert.Equal(t, "wav", converted.SpeechRequest.Params.ResponseFormat)

				request, err := gemini.ToGeminiSpeechRequest(converted.SpeechRequest)
				require.NoError(t, err)
				require.NotNil(t, request.GenerationConfig.SpeechConfig)
				assert.Equal(t, "Kore", request.GenerationConfig.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig.VoiceName)
			})
		}
	}
}

// speechCaptureUpstream records the body of the last request and answers with audio.
type speechCaptureUpstream struct {
	mu   sync.Mutex
	body []byte
}

func (u *speechCaptureUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.body = body
	u.mu.Unlock()
	w.Header().Set("Content-Type", "audio/mpeg")
	_, _ = w.Write([]byte("ID3-audio"))
}

func (u *speechCaptureUpstream) last() []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.body
}

// openAISpeechTestAccount serves one provider (OpenAI unless provider is set) at baseURL. With base set,
// it is a custom provider built on base.
type openAISpeechTestAccount struct {
	baseURL  string
	provider schemas.ModelProvider
	base     schemas.ModelProvider
}

func (a openAISpeechTestAccount) servedProvider() schemas.ModelProvider {
	if a.provider == "" {
		return schemas.OpenAI
	}
	return a.provider
}

func (a openAISpeechTestAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{a.servedProvider()}, nil
}

func (a openAISpeechTestAccount) GetKeysForProvider(_ context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	if p != a.servedProvider() {
		return nil, nil
	}
	return []schemas.Key{{ID: "speech-test-key", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1.0}}, nil
}

func (a openAISpeechTestAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if p != a.servedProvider() {
		return nil, fmt.Errorf("unsupported provider %s", p)
	}
	network := schemas.DefaultNetworkConfig
	network.BaseURL = a.baseURL
	config := &schemas.ProviderConfig{NetworkConfig: network, ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize}
	if a.base != "" {
		config.CustomProviderConfig = &schemas.CustomProviderConfig{BaseProviderType: a.base}
	}
	return config, nil
}

// GetConfiguredMCPClients lists no MCP clients: this account configures none.
func (a openAISpeechTestAccount) GetConfiguredMCPClients() ([]string, error) {
	return nil, nil
}

// GetConfigForMCPClient finds no MCP client: this account configures none.
func (a openAISpeechTestAccount) GetConfigForMCPClient(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfigForMCPClientByName finds no MCP client: this account configures none.
func (a openAISpeechTestAccount) GetConfigForMCPClientByName(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfiguredRelays lists no relays: this account configures none.
func (a openAISpeechTestAccount) GetConfiguredRelays() ([]string, error) {
	return nil, nil
}

// GetConfigForRelay finds no relay: this account configures none.
func (a openAISpeechTestAccount) GetConfigForRelay(string) (*schemas.RelayConfig, error) {
	return nil, nil
}

// GetConfiguredAgents serves no agent registrations.
func (a openAISpeechTestAccount) GetConfiguredAgents() ([]string, error) {
	return nil, nil
}

// GetConfigForAgent serves no agent registration.
func (a openAISpeechTestAccount) GetConfigForAgent(string) (*schemas.AgentRegistration, error) {
	return nil, nil
}

// TestOpenAISpeechRouteForwardsExtraParamsOnlyWhenNestedAndOptedIn pins how a provider-specific speech
// field (a Cloud TTS volume_gain_db) reaches the provider on the OpenAI-compatible route: nested under
// extra_params with x-bf-passthrough-extra-params: true, the same opt-in chat completions use.
func TestOpenAISpeechRouteForwardsExtraParamsOnlyWhenNestedAndOptedIn(t *testing.T) {
	upstream := &speechCaptureUpstream{}
	server := httptest.NewServer(upstream)
	defer server.Close()
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: openAISpeechTestAccount{baseURL: server.URL},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	r := router.New()
	NewOpenAIRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, func(next fasthttp.RequestHandler) fasthttp.RequestHandler { return next })

	send := func(optIn bool, body string) []byte {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI("/openai/v1/audio/speech")
		ctx.Request.Header.SetContentType("application/json")
		if optIn {
			ctx.Request.Header.Set("x-bf-passthrough-extra-params", "true")
		}
		ctx.Request.SetBodyString(body)
		r.Handler(&ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
		return upstream.last()
	}

	t.Run("nested under extra_params with the header reaches the provider", func(t *testing.T) {
		sent := send(true, `{"model":"openai/tts-1","input":"hello","voice":"alloy","extra_params":{"volume_gain_db":3}}`)
		assert.Equal(t, float64(3), gjson.GetBytes(sent, "volume_gain_db").Num, "sent: %s", sent)
		assert.False(t, gjson.GetBytes(sent, "extra_params").Exists(), "the wrapper itself must not reach the provider: %s", sent)
	})
	t.Run("nested without the header stays out", func(t *testing.T) {
		sent := send(false, `{"model":"openai/tts-1","input":"hello","voice":"alloy","extra_params":{"volume_gain_db":3}}`)
		assert.False(t, gjson.GetBytes(sent, "volume_gain_db").Exists(), "sent: %s", sent)
	})
}

// speechAudioUpstream answers every request with fixed audio bytes.
type speechAudioUpstream struct{ audio []byte }

func (u speechAudioUpstream) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(u.audio)
}

// Gemini TTS answers in headerless 24 kHz PCM, which the gateway passes through when no response_format
// or pcm is asked for. The label must say so: a client that trusts audio/mpeg or speech.mp3 cannot play it.
func TestOpenAISpeechRouteLabelsGeminiPCMAsPCM(t *testing.T) {
	pcm := []byte{0x14, 0x00, 0x0e, 0x00, 0x0a, 0x00, 0x07, 0x00}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"audio/L16;codec=pcm;rate=24000","data":"` +
			base64.StdEncoding.EncodeToString(pcm) + `"}}]}}]}`))
	}))
	defer server.Close()

	for _, account := range []openAISpeechTestAccount{
		{baseURL: server.URL + "/v1beta", provider: schemas.Gemini},
		{baseURL: server.URL + "/v1beta", provider: "my-gemini", base: schemas.Gemini},
	} {
		client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
			Account: account,
			Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
		})
		require.NoError(t, err)
		t.Cleanup(client.Shutdown)
		r := router.New()
		NewOpenAIRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, func(next fasthttp.RequestHandler) fasthttp.RequestHandler { return next })

		for _, tc := range []struct {
			name, format, contentType, filename string
			wav                                 bool
		}{
			{"no format", "", "audio/L16;codec=pcm;rate=24000", "speech.pcm", false},
			{"pcm", "pcm", "audio/L16;codec=pcm;rate=24000", "speech.pcm", false},
			{"wav", "wav", "audio/wav", "speech.wav", true},
		} {
			t.Run(string(account.provider)+"/"+tc.name, func(t *testing.T) {
				body := `{"model":"` + string(account.provider) + `/gemini-2.5-flash-preview-tts","input":"hello","voice":"Kore"`
				if tc.format != "" {
					body += `,"response_format":"` + tc.format + `"`
				}
				var ctx fasthttp.RequestCtx
				ctx.Request.Header.SetMethod(fasthttp.MethodPost)
				ctx.Request.SetRequestURI("/openai/v1/audio/speech")
				ctx.Request.Header.SetContentType("application/json")
				ctx.Request.SetBodyString(body + "}")
				r.Handler(&ctx)

				require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
				if tc.wav {
					assert.Equal(t, pcm, ctx.Response.Body()[44:], "the wav wraps the samples unchanged")
				} else {
					assert.Equal(t, pcm, ctx.Response.Body())
				}
				assert.Equal(t, tc.contentType, string(ctx.Response.Header.ContentType()))
				assert.Equal(t, "attachment; filename="+tc.filename, string(ctx.Response.Header.Peek("Content-Disposition")))
			})
		}
	}
}

// speechReplayAccount serves two custom providers from one upstream: my-gemini is built on Gemini and
// my-openai on OpenAI.
type speechReplayAccount struct{ openAISpeechTestAccount }

func (a speechReplayAccount) of(p schemas.ModelProvider) openAISpeechTestAccount {
	if p == "my-gemini" {
		return openAISpeechTestAccount{baseURL: a.baseURL + "/v1beta", provider: p, base: schemas.Gemini}
	}
	return openAISpeechTestAccount{baseURL: a.baseURL, provider: "my-openai", base: schemas.OpenAI}
}

func (a speechReplayAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{"my-gemini", "my-openai"}, nil
}

func (a speechReplayAccount) GetKeysForProvider(ctx context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	return a.of(p).GetKeysForProvider(ctx, p)
}

func (a speechReplayAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	return a.of(p).GetConfigForProvider(p)
}

// TestSpeechRoutesLabelAReplayByTheProviderThatMadeIt pins that a cached answer shared between providers
// (cache_by_provider off) is labelled by the provider that made the audio, not the one asked for it, on
// the OpenAI route and on both GenAI speech routes, for an exact repeat and for a semantic hit.
func TestSpeechRoutesLabelAReplayByTheProviderThatMadeIt(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		testSpeechReplayLabels(t, semanticcache.Config{Dimension: 1})
	})
	t.Run("semantic", func(t *testing.T) {
		testSpeechReplayLabels(t, semanticcache.Config{Dimension: 32, Provider: "embedder", EmbeddingModel: "fake"})
	})
}

// speechReplayRewording marks an input as a rewording of the input it is appended to.
const speechReplayRewording = " reworded"

// speechReplayEmbeddings embeds each distinct input on its own axis and its rewording close to it.
func speechReplayEmbeddings() semanticcache.EmbeddingRequestExecutor {
	var mu sync.Mutex
	axes := map[string]int{}
	return func(_ *schemas.BifrostContext, req *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		input, reworded := strings.CutSuffix(*req.Input[0].Content[0].Text, speechReplayRewording)
		mu.Lock()
		defer mu.Unlock()
		if _, ok := axes[input]; !ok {
			axes[input] = len(axes)
		}
		vector := make([]float64, 32)
		vector[axes[input]] = 1
		if reworded {
			vector[31] = 0.3
		}
		return &schemas.BifrostEmbeddingResponse{
			Data:  []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: vector}}},
			Usage: &schemas.BifrostLLMUsage{TotalTokens: 1},
		}, nil
	}
}

func testSpeechReplayLabels(t *testing.T, cacheConfig semanticcache.Config) {
	const (
		l16    = "audio/L16;codec=pcm;rate=24000"
		mp3    = "ID3\x04\x00mp3-frames"
		gemini = `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"audio/L16;codec=pcm;rate=24000","data":"FAAOAAoABwA="}}]},"finishReason":"STOP"}]}`
	)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(r.URL.Path, ":streamGenerateContent"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+gemini+"\n\n")
		case strings.HasPrefix(r.URL.Path, "/v1beta/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, gemini)
		case gjson.GetBytes(body, "stream_format").Exists() || gjson.GetBytes(body, "stream").Bool():
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"speech.audio.delta","audio":"`+base64.StdEncoding.EncodeToString([]byte(mp3))+"\"}\n\n"+
				`data: {"type":"speech.audio.done","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`+"\n\n")
		default:
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = io.WriteString(w, mp3)
		}
	}))
	defer upstream.Close()
	log := bifrost.NewNoOpLogger()
	store, err := vectorstore.NewVectorStore(t.Context(), &vectorstore.Config{Enabled: true, Type: vectorstore.VectorStoreTypeChromem, Config: vectorstore.ChromemConfig{}}, log)
	require.NoError(t, err)
	cacheConfig.DefaultCacheKey, cacheConfig.CacheByProvider = "speech", new(false)
	plugin, err := semanticcache.Init(t.Context(), &cacheConfig, log, store)
	require.NoError(t, err)
	cache := plugin.(*semanticcache.Plugin)
	cache.SetEmbeddingRequestExecutor(speechReplayEmbeddings())
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
		Account:    speechReplayAccount{openAISpeechTestAccount{baseURL: upstream.URL}},
		Logger:     log,
		LLMPlugins: []schemas.LLMPlugin{cache},
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	r := router.New()
	pass := func(next fasthttp.RequestHandler) fasthttp.RequestHandler { return next }
	NewOpenAIRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, pass)
	NewGenAIRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, pass)

	const model = "/gemini-2.5-flash-preview-tts"
	genAIBody := `{"contents":[{"role":"user","parts":[{"text":"%s"}]}],"generationConfig":{"responseModalities":["AUDIO"],"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Kore"}}}}}`
	genAILabel := func(body []byte) string {
		return gjson.GetBytes(body, "candidates.0.content.parts.0.inlineData.mimeType").String()
	}
	for _, route := range []struct {
		name     string
		request  func(provider, input string) (uri, body string)
		label    func(ctx *fasthttp.RequestCtx, body []byte) string
		pcm, mp3 string
	}{
		{"openai", func(provider, input string) (string, string) {
			return "/openai/v1/audio/speech", `{"model":"` + provider + model + `","voice":"Kore","input":"` + input + `"}`
		}, func(ctx *fasthttp.RequestCtx, _ []byte) string {
			return string(ctx.Response.Header.ContentType()) + " " + string(ctx.Response.Header.Peek("Content-Disposition"))
		}, l16 + " attachment; filename=speech.pcm", "audio/mpeg attachment; filename=speech.mp3"},
		{"genai", func(provider, input string) (string, string) {
			return "/genai/v1beta/models/" + provider + model + ":generateContent", fmt.Sprintf(genAIBody, input)
		}, func(_ *fasthttp.RequestCtx, body []byte) string { return genAILabel(body) }, l16, "audio/mp3"},
		{"genai stream", func(provider, input string) (string, string) {
			return "/genai/v1beta/models/" + provider + model + ":streamGenerateContent?alt=sse", fmt.Sprintf(genAIBody, input)
		}, func(_ *fasthttp.RequestCtx, body []byte) string {
			first, _, _ := bytes.Cut(bytes.TrimPrefix(body, []byte("data: ")), []byte("\n"))
			return genAILabel(first)
		}, l16, "audio/mp3"},
	} {
		for _, tc := range []struct {
			maker, asker, label string
		}{
			{"my-openai", "my-gemini", route.mp3},
			{"my-gemini", "my-openai", route.pcm},
			{"my-gemini", "my-gemini", route.pcm},
			{"my-openai", "my-openai", route.mp3},
		} {
			name := route.name + "/" + tc.maker + " for " + tc.asker
			t.Run(name, func(t *testing.T) {
				send := func(provider, input string) (*fasthttp.RequestCtx, []byte) {
					uri, body := route.request(provider, input)
					ctx := &fasthttp.RequestCtx{}
					ctx.Request.Header.SetMethod(fasthttp.MethodPost)
					ctx.Request.SetRequestURI(uri)
					ctx.Request.Header.SetContentType("application/json")
					ctx.Request.SetBodyString(body)
					r.Handler(ctx)
					answer := ctx.Response.Body()
					require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body: %s", answer)
					return ctx, answer
				}
				ctx, made := send(tc.maker, name)
				assert.Equal(t, tc.label, route.label(ctx, made), "as made: %s", made)
				cache.WaitForPendingOperations()
				calls := upstreamCalls.Load()
				replays := []struct{ hitType, input string }{{"direct", name}}
				if cacheConfig.Provider != "" {
					replays = append(replays, struct{ hitType, input string }{"semantic", name + speechReplayRewording})
				}
				for _, replay := range replays {
					ctx, answer := send(tc.asker, replay.input)
					require.Equal(t, calls, upstreamCalls.Load(), "the %s hit comes from the cache", replay.hitType)
					assert.Equal(t, replay.hitType, string(ctx.Response.Header.Peek(lib.HeaderBifrostCacheHitType)))
					assert.Equal(t, tc.label, route.label(ctx, answer), "%s hit: %s", replay.hitType, answer)
					if route.name == "openai" {
						assert.Equal(t, made, answer, "the %s hit replays the audio", replay.hitType)
					}
				}
			})
		}
	}
}

// TestOpenAISpeechRouteLabelsTheAudioItReturns pins that the Content-Type and the attachment filename
// follow the audio, not a fixed mp3 label.
func TestOpenAISpeechRouteLabelsTheAudioItReturns(t *testing.T) {
	for _, tc := range []struct {
		name        string
		format      string
		audio       []byte
		contentType string
		filename    string
	}{
		{"wav", "wav", []byte("RIFF\x24\x00\x00\x00WAVEfmt "), "audio/wav", "speech.wav"},
		{"ogg opus", "opus", []byte("OggS\x00\x02opus-frames"), "audio/ogg", "speech.opus"},
		{"flac", "flac", []byte("fLaC\x00\x00\x00\x22flac-frames"), "audio/flac", "speech.flac"},
		{"mp3", "mp3", []byte("ID3\x04\x00mp3-frames"), "audio/mpeg", "speech.mp3"},
		{"no format", "", []byte("ID3\x04\x00mp3-frames"), "audio/mpeg", "speech.mp3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(speechAudioUpstream{audio: tc.audio})
			defer server.Close()
			client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
				Account: openAISpeechTestAccount{baseURL: server.URL},
				Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
			})
			require.NoError(t, err)
			t.Cleanup(client.Shutdown)
			r := router.New()
			NewOpenAIRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, func(next fasthttp.RequestHandler) fasthttp.RequestHandler { return next })

			body := `{"model":"openai/tts-1","input":"hello","voice":"alloy"`
			if tc.format != "" {
				body += `,"response_format":"` + tc.format + `"`
			}
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("/openai/v1/audio/speech")
			ctx.Request.Header.SetContentType("application/json")
			ctx.Request.SetBodyString(body + "}")
			r.Handler(&ctx)

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
			assert.Equal(t, tc.audio, ctx.Response.Body())
			assert.Equal(t, tc.contentType, string(ctx.Response.Header.ContentType()))
			assert.Equal(t, "attachment; filename="+tc.filename, string(ctx.Response.Header.Peek("Content-Disposition")))
		})
	}
}

// OpenAI's /v1/images/edits also takes application/json with images referenced by image_url, so
// the native route must read that form instead of failing multipart parsing.
func TestParseOpenAIImageEditRequest_JSONImageURL(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetContentType("application/json")
	ctx.Request.SetBodyString(`{"model":"gpt-image-2","prompt":"make it frosted","size":"1024x1024","stream":true,` +
		`"images":[{"image_url":"https://example.com/scones.jpg"},{"image_url":"data:image/png;base64,aGk="}],` +
		`"mask":{"image_url":"data:image/png;base64,bWFzaw=="}}`)

	req := &openai.OpenAIImageEditRequest{}
	require.NoError(t, parseOpenAIImageEditMultipartRequest(ctx, req))
	assert.Equal(t, "gpt-image-2", req.Model)
	require.NotNil(t, req.Input)
	assert.Equal(t, "make it frosted", req.Input.Prompt)
	require.Len(t, req.Input.Images, 2)
	assert.Equal(t, "https://example.com/scones.jpg", req.Input.Images[0].URL)
	assert.Equal(t, "data:image/png;base64,aGk=", req.Input.Images[1].URL)
	assert.Equal(t, []byte("mask"), req.Mask)
	require.NotNil(t, req.Size)
	assert.Equal(t, "1024x1024", *req.Size)
	require.NotNil(t, req.Stream)
	assert.True(t, *req.Stream)
}

// A file_id reference cannot be carried through Bifrost, so it is refused rather than dropped.
func TestParseOpenAIImageEditRequest_JSONFileIDRefused(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetContentType("application/json")
	ctx.Request.SetBodyString(`{"model":"gpt-image-2","prompt":"p","images":[{"file_id":"file-abc"}]}`)
	err := parseOpenAIImageEditMultipartRequest(ctx, &openai.OpenAIImageEditRequest{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "file_id")
}

func TestOpenAIRawPassthroughUnaryCustomTools(t *testing.T) {
	names := map[string]struct{}{"blue": {}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	checked := 0
	for _, route := range CreateOpenAIRouteConfigs("/openai", &mockHandlerStore{}) {
		switch route.Path {
		case "/openai/v1/chat/completions":
			checked++
			t.Run("chat", func(t *testing.T) {
				raw := `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"blue","arguments":"{\"input\":\"PING\"}"}}]}}]}`
				var resp schemas.BifrostChatResponse
				require.NoError(t, json.Unmarshal([]byte(raw), &resp))
				resp.ExtraFields = schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI, RawResponse: raw}
				providerUtils.RestoreChatCustomToolCalls(&schemas.BifrostChatRequest{CustomToolNames: names}, &resp)
				require.NotNil(t, resp.Choices[0].Message.ToolCalls[0].Custom)
				require.Equal(t, "PING", resp.Choices[0].Message.ToolCalls[0].Custom.Input)
				wire, err := route.ChatResponseConverter(ctx, &resp)
				require.NoError(t, err)
				require.Equal(t, raw, wire)
			})
		case "/openai/v1/responses":
			checked++
			t.Run("responses", func(t *testing.T) {
				raw := `{"output":[{"type":"function_call","name":"blue","arguments":"{\"input\":\"PING\"}"}]}`
				var resp schemas.BifrostResponsesResponse
				require.NoError(t, json.Unmarshal([]byte(raw), &resp))
				resp.ExtraFields = schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI, RawResponse: raw}
				providerUtils.RestoreResponsesToolCalls(&schemas.BifrostResponsesRequest{CustomToolNames: names}, &resp)
				require.NotNil(t, resp.Output[0].ResponsesCustomToolCall)
				require.Equal(t, "PING", resp.Output[0].ResponsesCustomToolCall.Input)
				wire, err := route.ResponsesResponseConverter(ctx, &resp)
				require.NoError(t, err)
				require.Equal(t, raw, wire)
			})
		}
	}
	require.Equal(t, 2, checked, "expected both OpenAI SDK routes")
}

func TestOpenAIRawPassthroughRestoredCustomTools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	names := map[string]struct{}{"blue": {}}
	var chat, responses *StreamConfig
	for _, route := range CreateOpenAIRouteConfigs("/openai", &mockHandlerStore{}) {
		switch route.Path {
		case "/openai/v1/chat/completions":
			chat = route.StreamConfig
		case "/openai/v1/responses":
			responses = route.StreamConfig
		}
	}
	require.NotNil(t, chat)
	require.NotNil(t, responses)

	// The quote ends the JSON string, and shares a provider frame with the input.
	t.Run("chat", func(t *testing.T) {
		var inputs []string
		run := providerUtils.WrapChatCustomToolRestorePostHookRunner(func(ctx *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			_, wire, err := chat.ChatStreamResponseConverter(ctx, r.ChatResponse)
			require.NoError(t, err)
			body, err := json.Marshal(wire)
			require.NoError(t, err)
			tool := gjson.GetBytes(body, "choices.0.delta.tool_calls.0")
			require.True(t, tool.Get("custom").Exists(), "%s", body)
			inputs = append(inputs, tool.Get("custom.input").String())
			return r, e
		}, &schemas.BifrostChatRequest{CustomToolNames: names})
		for _, raw := range []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"blue","arguments":""}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"input\":\""}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"PING\""}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}}]}`,
		} {
			var chunk schemas.BifrostChatResponse
			require.NoError(t, json.Unmarshal([]byte(raw), &chunk))
			chunk.ExtraFields = schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI, RawResponse: raw}
			run(ctx, &schemas.BifrostResponse{ChatResponse: &chunk}, nil)
			require.Equal(t, raw, chunk.ExtraFields.RawResponse, "logging retains the original capture")
		}
		require.Equal(t, []string{"", "PING"}, inputs)
	})

	t.Run("responses", func(t *testing.T) {
		var types []string
		run := providerUtils.WrapResponsesToolRestorePostHookRunner(func(ctx *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			label, wire, err := responses.ResponsesStreamResponseConverter(ctx, r.ResponsesStreamResponse)
			require.NoError(t, err)
			body, err := json.Marshal(wire)
			require.NoError(t, err)
			require.Equal(t, label, gjson.GetBytes(body, "type").String(), "%s", body)
			types = append(types, label)
			switch label {
			case "response.custom_tool_call_input.delta":
				require.Equal(t, "PING", gjson.GetBytes(body, "delta").String())
			case "response.custom_tool_call_input.done":
				require.Equal(t, "PING", gjson.GetBytes(body, "input").String())
			case "response.output_item.added", "response.output_item.done":
				require.Equal(t, "custom_tool_call", gjson.GetBytes(body, "item.type").String())
			case "response.completed":
				require.Equal(t, "PING", gjson.GetBytes(body, "response.output.0.input").String())
			}
			return r, e
		}, &schemas.BifrostResponsesRequest{CustomToolNames: names})
		for _, raw := range []string{
			`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","name":"blue","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"input\":\""}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"PING\""}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"}"}`,
			`{"type":"response.function_call_arguments.done","item_id":"fc_1","arguments":"{\"input\":\"PING\"}"}`,
			`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_1","name":"blue","arguments":"{\"input\":\"PING\"}"}}`,
			`{"type":"response.completed","response":{"output":[{"type":"function_call","id":"fc_1","name":"blue","arguments":"{\"input\":\"PING\"}"}]}}`,
		} {
			var chunk schemas.BifrostResponsesStreamResponse
			require.NoError(t, json.Unmarshal([]byte(raw), &chunk))
			chunk.ExtraFields = schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI, RawResponse: raw}
			run(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &chunk}, nil)
			require.Equal(t, raw, chunk.ExtraFields.RawResponse)
		}
		require.Equal(t, []string{"response.output_item.added", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.output_item.done", "response.completed"}, types)
	})
}

func BenchmarkOpenAIChatRawPassthrough(b *testing.B) {
	chunk := &schemas.BifrostChatResponse{ExtraFields: schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI, RawResponse: `{"choices":[]}`}}
	b.ReportAllocs()
	for b.Loop() {
		_, _, _ = openAIChatStreamWireConverter(nil, chunk)
	}
}
