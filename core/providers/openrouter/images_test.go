package openrouter_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/openrouter"
	"github.com/maximhq/bifrost/core/schemas"
)

const (
	fluxModel = "black-forest-labs/flux-3-1-image"

	// imageB64 is a few bytes of base64, standing in for an image body.
	imageB64 = "aGVsbG8gaW1hZ2U="

	imageB64ResponseBody = `{
  "created": 1748372400,
  "data": [{"b64_json": "` + imageB64 + `", "media_type": "image/png"}],
  "usage": {
    "prompt_tokens": 12,
    "completion_tokens": 4175,
    "total_tokens": 4187,
    "completion_tokens_details": {"image_tokens": 4175, "reasoning_tokens": 0},
    "cost": 0.0412
  }
}`

	imageURLResponseBody = `{
  "created": 1748372400,
  "expires_at": 1748458800,
  "data": [
    {"url": "https://storage.example.com/v1/a.webp", "media_type": "image/webp"},
    {"url": "https://storage.example.com/v1/b.webp", "media_type": "image/webp"}
  ],
  "usage": {"prompt_tokens": 0, "completion_tokens": 8350, "total_tokens": 8350, "cost": 0.0824}
}`
)

func newImageTestProvider(baseURL string) *openrouter.OpenRouterProvider {
	return openrouter.NewOpenRouterProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: baseURL, DefaultRequestTimeoutInSeconds: 10},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
}

func newImageRequest(model string, params *schemas.ImageGenerationParameters) *schemas.BifrostImageGenerationRequest {
	return &schemas.BifrostImageGenerationRequest{
		Provider: schemas.OpenRouter,
		Model:    model,
		Input:    &schemas.ImageGenerationInput{Prompt: "a red panda astronaut"},
		Params:   params,
	}
}

type capturedImageCall struct {
	method string
	path   string
	auth   string
	ctype  string
	body   map[string]any
}

// imageServer answers every request with status and body, recording what it received.
func imageServer(t *testing.T, status int, body string, calls *[]capturedImageCall) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call := capturedImageCall{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), ctype: r.Header.Get("Content-Type")}
		_ = json.Unmarshal(raw, &call.body)
		*calls = append(*calls, call)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func imageTestContext() *schemas.BifrostContext {
	return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
}

var imageTestKey = schemas.Key{Value: schemas.SecretVar{Val: "test-api-key"}}

// TestImageGeneration_RequestShape pins the endpoint, auth and body: FLUX is served only by
// POST /api/v1/images, with the model id passed through untouched.
func TestImageGeneration_RequestShape(t *testing.T) {
	var calls []capturedImageCall
	server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)

	params := &schemas.ImageGenerationParameters{
		N:                 schemas.Ptr(2),
		Size:              schemas.Ptr("1K"),
		AspectRatio:       schemas.Ptr("16:9"),
		Quality:           schemas.Ptr("high"),
		Background:        schemas.Ptr("transparent"),
		OutputFormat:      schemas.Ptr("webp"),
		OutputCompression: schemas.Ptr(80),
		ResponseFormat:    schemas.Ptr("url"),
		Seed:              schemas.Ptr(42),
		User:              schemas.Ptr("end-user-1"),
		InputImages:       []string{"https://example.com/ref.png", "data:image/png;base64,AAAA", "  "},
		// Not part of OpenRouter's images API, so they must not reach the wire.
		Moderation:        schemas.Ptr("low"),
		Style:             schemas.Ptr("vivid"),
		NegativePrompt:    schemas.Ptr("blurry"),
		NumInferenceSteps: schemas.Ptr(30),
		PartialImages:     schemas.Ptr(2),
	}

	_, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, params))
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	if len(calls) != 1 {
		t.Fatalf("expected one upstream call, got %d", len(calls))
	}

	call := calls[0]
	if call.method != http.MethodPost || call.path != "/v1/images" {
		t.Errorf("expected POST /v1/images, got %s %s", call.method, call.path)
	}
	if call.auth != "Bearer test-api-key" {
		t.Errorf("expected bearer auth, got %q", call.auth)
	}
	if call.ctype != "application/json" {
		t.Errorf("expected JSON content type, got %q", call.ctype)
	}

	want := map[string]any{
		"model":              fluxModel,
		"prompt":             "a red panda astronaut",
		"n":                  float64(2),
		"size":               "1K",
		"aspect_ratio":       "16:9",
		"quality":            "high",
		"background":         "transparent",
		"output_format":      "webp",
		"output_compression": float64(80),
		"response_format":    "url",
		"seed":               float64(42),
		"user":               "end-user-1",
		"input_references": []any{
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/ref.png"}},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
		},
	}
	gotJSON, _ := json.Marshal(call.body)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("request body mismatch\n got: %s\nwant: %s", gotJSON, wantJSON)
	}
}

// TestImageGeneration_MinimalRequestOmitsOptionalFields keeps a bare request bare, so OpenRouter
// applies its own defaults (b64_json output, model default size).
func TestImageGeneration_MinimalRequestOmitsOptionalFields(t *testing.T) {
	var calls []capturedImageCall
	server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)

	if _, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, nil)); bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	if len(calls[0].body) != 2 || calls[0].body["model"] != fluxModel || calls[0].body["prompt"] != "a red panda astronaut" {
		t.Errorf("expected only model and prompt, got %v", calls[0].body)
	}
}

// TestImageGeneration_ModelIdPassthrough covers ids with the shapes OpenRouter uses: a vendor
// prefix, a version suffix and a routing variant must all arrive exactly as given.
func TestImageGeneration_ModelIdPassthrough(t *testing.T) {
	for _, model := range []string{fluxModel, "bytedance-seed/seedream-4.5", "google/gemini-2.5-flash-image:free"} {
		t.Run(model, func(t *testing.T) {
			var calls []capturedImageCall
			server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)
			if _, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(model, nil)); bifrostErr != nil {
				t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
			}
			if got := calls[0].body["model"]; got != model {
				t.Errorf("model changed on the way out: got %v, want %s", got, model)
			}
		})
	}
}

// TestImageGeneration_ExtraParamsOnlyWithPassthrough pins that provider-specific parameters (such
// as OpenRouter's provider preferences) are sent only when extra-param passthrough is enabled,
// the same rule every other provider follows.
func TestImageGeneration_ExtraParamsOnlyWithPassthrough(t *testing.T) {
	params := func() *schemas.ImageGenerationParameters {
		return &schemas.ImageGenerationParameters{
			ExtraParams: map[string]any{"provider": map[string]any{"order": []any{"black-forest-labs"}}},
		}
	}

	t.Run("off", func(t *testing.T) {
		var calls []capturedImageCall
		server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)
		if _, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, params())); bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
		}
		if _, sent := calls[0].body["provider"]; sent {
			t.Errorf("extra params leaked without passthrough: %v", calls[0].body)
		}
	})

	t.Run("on", func(t *testing.T) {
		var calls []capturedImageCall
		server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)
		ctx := imageTestContext()
		ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
		if _, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(ctx, imageTestKey, newImageRequest(fluxModel, params())); bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
		}
		provider, _ := calls[0].body["provider"].(map[string]any)
		if order, _ := provider["order"].([]any); len(order) != 1 || order[0] != "black-forest-labs" {
			t.Errorf("extra params not forwarded with passthrough: %v", calls[0].body)
		}
	})
}

// TestImageGeneration_B64Response maps an inline-bytes response, with usage and the billed cost.
func TestImageGeneration_B64Response(t *testing.T) {
	var calls []capturedImageCall
	server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)

	resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, nil))
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}

	if resp.Created != 1748372400 {
		t.Errorf("created not mapped: %d", resp.Created)
	}
	if len(resp.Data) != 1 || resp.Data[0].B64JSON != imageB64 || resp.Data[0].URL != "" || resp.Data[0].Index != 0 {
		t.Errorf("image not mapped: %+v", resp.Data)
	}
	if resp.ImageGenerationResponseParameters == nil || resp.OutputFormat != "png" {
		t.Errorf("output format not taken from media_type: %+v", resp.ImageGenerationResponseParameters)
	}

	usage := resp.Usage
	if usage == nil {
		t.Fatal("usage not mapped")
	}
	if usage.InputTokens != 12 || usage.OutputTokens != 4175 || usage.TotalTokens != 4187 {
		t.Errorf("token counts not mapped: %+v", usage)
	}
	if usage.OutputTokensDetails == nil || usage.OutputTokensDetails.ImageTokens != 4175 {
		t.Errorf("image tokens not mapped: %+v", usage.OutputTokensDetails)
	}
	if usage.Cost == nil || usage.Cost.TotalCost != 0.0412 {
		t.Errorf("billed cost not carried: %+v", usage.Cost)
	}
}

// TestImageGeneration_URLResponse maps signed-URL images, one entry per image, in order, and a
// usage block that reports no image-token breakdown.
func TestImageGeneration_URLResponse(t *testing.T) {
	var calls []capturedImageCall
	server := imageServer(t, http.StatusOK, imageURLResponseBody, &calls)

	resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey,
		newImageRequest(fluxModel, &schemas.ImageGenerationParameters{N: schemas.Ptr(2), ResponseFormat: schemas.Ptr("url")}))
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}

	if len(resp.Data) != 2 {
		t.Fatalf("expected 2 images, got %d", len(resp.Data))
	}
	for i, want := range []string{"https://storage.example.com/v1/a.webp", "https://storage.example.com/v1/b.webp"} {
		if resp.Data[i].URL != want || resp.Data[i].B64JSON != "" || resp.Data[i].Index != i {
			t.Errorf("image %d not mapped: %+v", i, resp.Data[i])
		}
	}
	if resp.OutputFormat != "webp" {
		t.Errorf("output format not taken from media_type: %q", resp.OutputFormat)
	}
	// With no image-token breakdown every output token is an image token. The details must say
	// so: Bifrost's cost calculation adds an image count to them and then prices only what they
	// attribute, so details left empty would price the output at zero.
	if resp.Usage == nil || resp.Usage.OutputTokens != 8350 || resp.Usage.OutputTokensDetails == nil || resp.Usage.OutputTokensDetails.ImageTokens != 8350 {
		t.Errorf("usage not mapped: %+v", resp.Usage)
	}
	if resp.Usage.Cost == nil || resp.Usage.Cost.TotalCost != 0.0824 {
		t.Errorf("billed cost not carried: %+v", resp.Usage.Cost)
	}
}

// TestImageGeneration_ResponseWithoutUsageOrCost covers the reply of a free or BYOK request: no
// usage block at all, or a zero cost that must not be passed off as a billed price of zero.
func TestImageGeneration_ResponseWithoutUsageOrCost(t *testing.T) {
	for name, body := range map[string]string{
		"no usage":  `{"created": 1, "data": [{"b64_json": "` + imageB64 + `"}]}`,
		"zero cost": `{"created": 1, "data": [{"b64_json": "` + imageB64 + `"}], "usage": {"prompt_tokens": 1, "completion_tokens": 2, "total_tokens": 3, "cost": 0}}`,
		"null cost": `{"created": 1, "data": [{"b64_json": "` + imageB64 + `"}], "usage": {"prompt_tokens": 1, "completion_tokens": 2, "total_tokens": 3, "cost": null}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var calls []capturedImageCall
			server := imageServer(t, http.StatusOK, body, &calls)
			resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, nil))
			if bifrostErr != nil {
				t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
			}
			if len(resp.Data) != 1 || resp.Data[0].B64JSON != imageB64 {
				t.Errorf("image not mapped: %+v", resp.Data)
			}
			if resp.Usage != nil && resp.Usage.Cost != nil {
				t.Errorf("no billed cost was reported, got %+v", resp.Usage.Cost)
			}
			if resp.ImageGenerationResponseParameters != nil {
				t.Errorf("no media_type was reported, got params %+v", resp.ImageGenerationResponseParameters)
			}
		})
	}
}

// TestImageGeneration_ErrorMapping checks that every error status becomes a BifrostError with
// the status code and OpenRouter's message, and that a failure behind OpenRouter keeps the
// upstream provider's own words (error.metadata.raw), as the chat path does.
func TestImageGeneration_ErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		wantMessage string
	}{
		{"bad request", http.StatusBadRequest, `{"error":{"code":400,"message":"Invalid request parameters"}}`, "Invalid request parameters"},
		{"unauthorized", http.StatusUnauthorized, `{"error":{"code":401,"message":"Missing Authentication header"}}`, "Missing Authentication header"},
		{"payment required", http.StatusPaymentRequired, `{"error":{"code":402,"message":"Insufficient credits. Add more using https://openrouter.ai/credits"}}`, "Insufficient credits. Add more using https://openrouter.ai/credits"},
		{"rate limited", http.StatusTooManyRequests, `{"error":{"code":429,"message":"Rate limit exceeded"}}`, "Rate limit exceeded"},
		{"server error", http.StatusInternalServerError, `{"error":{"code":500,"message":"Internal Server Error"}}`, "Internal Server Error"},
		{
			"bad gateway keeps the upstream message",
			http.StatusBadGateway,
			`{"error":{"code":502,"message":"Provider returned error","metadata":{"provider_name":"Black Forest Labs","raw":"Content moderated: prompt rejected"}}}`,
			"Provider returned error (Black Forest Labs): Content moderated: prompt rejected",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []capturedImageCall
			server := imageServer(t, tc.status, tc.body, &calls)

			resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, nil))
			if resp != nil {
				t.Fatalf("expected no response on %d, got %+v", tc.status, resp)
			}
			if bifrostErr == nil || bifrostErr.Error == nil {
				t.Fatalf("expected a BifrostError on %d", tc.status)
			}
			if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != tc.status {
				t.Errorf("status code not carried: got %v, want %d", bifrostErr.StatusCode, tc.status)
			}
			if bifrostErr.Error.Message != tc.wantMessage {
				t.Errorf("message: got %q, want %q", bifrostErr.Error.Message, tc.wantMessage)
			}
		})
	}
}

// TestImageGeneration_MalformedSuccessBody ensures a 200 that is not JSON is an error rather than
// an empty image list that looks like a success.
func TestImageGeneration_MalformedSuccessBody(t *testing.T) {
	var calls []capturedImageCall
	server := imageServer(t, http.StatusOK, `<html>gateway hiccup</html>`, &calls)

	resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, nil))
	if resp != nil || bifrostErr == nil {
		t.Fatalf("expected an error for a non-JSON success body, got resp=%+v err=%v", resp, bifrostErr)
	}
}

// TestImageGeneration_RejectsEmptyPrompt checks that a request that can never succeed is a 400
// raised before any call to OpenRouter, not a billed request or an internal error.
func TestImageGeneration_RejectsEmptyPrompt(t *testing.T) {
	var calls []capturedImageCall
	server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)
	provider := newImageTestProvider(server.URL)

	for name, request := range map[string]*schemas.BifrostImageGenerationRequest{
		"nil input":    {Provider: schemas.OpenRouter, Model: fluxModel},
		"empty prompt": {Provider: schemas.OpenRouter, Model: fluxModel, Input: &schemas.ImageGenerationInput{Prompt: "  "}},
	} {
		t.Run(name, func(t *testing.T) {
			resp, bifrostErr := provider.ImageGeneration(imageTestContext(), imageTestKey, request)
			if resp != nil || bifrostErr == nil {
				t.Fatalf("expected an error, got resp=%+v err=%v", resp, bifrostErr)
			}
			if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusBadRequest {
				t.Errorf("expected a 400, got %v", bifrostErr.StatusCode)
			}
		})
	}
	if len(calls) != 0 {
		t.Errorf("an invalid request must not reach OpenRouter, got %d calls", len(calls))
	}
}

// TestImageGeneration_OutputTokenAttribution pins how completion tokens are attributed to image
// and reasoning tokens, which is what Bifrost's cost calculation prices when OpenRouter reports
// no cost: it adds an image count to the output details and prices only the tokens they attribute.
func TestImageGeneration_OutputTokenAttribution(t *testing.T) {
	for _, tc := range []struct {
		name          string
		usage         string
		wantImage     int
		wantReasoning int
		wantDetails   bool
	}{
		{"reported image tokens", `{"prompt_tokens":3,"completion_tokens":4175,"total_tokens":4178,"completion_tokens_details":{"image_tokens":4175}}`, 4175, 0, true},
		{"no breakdown", `{"prompt_tokens":3,"completion_tokens":4175,"total_tokens":4178}`, 4175, 0, true},
		{"null breakdown values", `{"prompt_tokens":3,"completion_tokens":4175,"total_tokens":4178,"completion_tokens_details":{"image_tokens":null,"reasoning_tokens":null}}`, 4175, 0, true},
		{"reasoning without image tokens", `{"prompt_tokens":3,"completion_tokens":4175,"total_tokens":4178,"completion_tokens_details":{"reasoning_tokens":175}}`, 4000, 175, true},
		{"reasoning with image tokens", `{"prompt_tokens":3,"completion_tokens":4175,"total_tokens":4178,"completion_tokens_details":{"image_tokens":4000,"reasoning_tokens":175}}`, 4000, 175, true},
		{"reasoning above completion", `{"prompt_tokens":3,"completion_tokens":100,"total_tokens":103,"completion_tokens_details":{"reasoning_tokens":175}}`, 0, 175, true},
		{"no completion tokens", `{"prompt_tokens":3,"completion_tokens":0,"total_tokens":3}`, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []capturedImageCall
			server := imageServer(t, http.StatusOK, `{"created":1,"data":[{"b64_json":"`+imageB64+`"}],"usage":`+tc.usage+`}`, &calls)
			resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, nil))
			if bifrostErr != nil {
				t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
			}
			details := resp.Usage.OutputTokensDetails
			if !tc.wantDetails {
				if details != nil {
					t.Errorf("expected no output details, got %+v", details)
				}
				return
			}
			if details == nil || details.ImageTokens != tc.wantImage || details.ReasoningTokens != tc.wantReasoning {
				t.Errorf("output details: got %+v, want image=%d reasoning=%d", details, tc.wantImage, tc.wantReasoning)
			}
		})
	}
}

// TestImageGeneration_InputImageNormalisation checks that every accepted form of Bifrost's
// input_images (URL, data URL, bare base64) reaches OpenRouter as a URL or data URL, and that an
// unusable one is a 400 before any call is made.
func TestImageGeneration_InputImageNormalisation(t *testing.T) {
	const barePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

	t.Run("bare base64 becomes a data URL", func(t *testing.T) {
		var calls []capturedImageCall
		server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)
		_, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey,
			newImageRequest(fluxModel, &schemas.ImageGenerationParameters{InputImages: []string{barePNG}}))
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
		}
		references, _ := calls[0].body["input_references"].([]any)
		if len(references) != 1 {
			t.Fatalf("expected one reference, got %v", calls[0].body["input_references"])
		}
		image, _ := references[0].(map[string]any)["image_url"].(map[string]any)
		if got, want := image["url"], "data:image/png;base64,"+barePNG; got != want {
			t.Errorf("bare base64 not turned into a data URL: got %v, want %s", got, want)
		}
	})

	for name, input := range map[string]string{
		"file scheme":     "file:///etc/passwd",
		"ftp scheme":      "ftp://example.com/a.png",
		"broken data url": "data:image/png;base64",
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			var calls []capturedImageCall
			server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)
			resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey,
				newImageRequest(fluxModel, &schemas.ImageGenerationParameters{InputImages: []string{input}}))
			if resp != nil || bifrostErr == nil {
				t.Fatalf("expected an error, got resp=%+v err=%v", resp, bifrostErr)
			}
			if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusBadRequest {
				t.Errorf("expected a 400, got %v", bifrostErr.StatusCode)
			}
			if len(calls) != 0 {
				t.Errorf("an invalid request must not reach OpenRouter, got %d calls", len(calls))
			}
		})
	}
}

// TestImageGeneration_SizeMapping pins how Bifrost's size becomes OpenRouter's size field, which
// takes a resolution tier or explicit pixels and has no "auto".
func TestImageGeneration_SizeMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		size *string
		want any // nil means the field must be absent
	}{
		{"unset", nil, nil},
		{"empty", schemas.Ptr(""), nil},
		{"auto is left to the model", schemas.Ptr("auto"), nil},
		{"auto in any case", schemas.Ptr(" AUTO "), nil},
		{"tier 512", schemas.Ptr("512"), "512"},
		{"tier 1K", schemas.Ptr("1K"), "1K"},
		{"tier lower case", schemas.Ptr("2k"), "2K"},
		{"fractional tier", schemas.Ptr("1.5k"), "1.5K"},
		{"pixels", schemas.Ptr("1024x1024"), "1024x1024"},
		{"pixels upper case separator", schemas.Ptr("1792X1024"), "1792x1024"},
		{"surrounding space", schemas.Ptr(" 4K "), "4K"},
		{"unknown value is sent as given", schemas.Ptr("huge"), "huge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []capturedImageCall
			server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)
			_, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey,
				newImageRequest(fluxModel, &schemas.ImageGenerationParameters{Size: tc.size}))
			if bifrostErr != nil {
				t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
			}
			got, sent := calls[0].body["size"]
			if tc.want == nil {
				if sent {
					t.Errorf("size must be omitted, got %v", got)
				}
				return
			}
			if got != tc.want {
				t.Errorf("size: got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestImageGeneration_GenerationIDFromHeader checks that the response id comes from the
// x-generation-id header, since OpenRouter's images body has none, and that the documented
// example response maps as expected.
func TestImageGeneration_GenerationIDFromHeader(t *testing.T) {
	const docsExample = `{"created":1748372400,"data":[{"media_type":"image/png","url":"https://storage.example.com/v1/x"}],"expires_at":1748458800,"usage":{"completion_tokens":4175,"cost":0.04,"prompt_tokens":0,"total_tokens":4175}}`

	for name, header := range map[string]string{
		"canonical":  "X-Generation-Id",
		"lower case": "x-generation-id",
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header()[header] = []string{"gen-abc123"}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, docsExample)
			}))
			t.Cleanup(server.Close)

			resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, nil))
			if bifrostErr != nil {
				t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
			}
			if resp.ID != "gen-abc123" {
				t.Errorf("id not taken from the header: %q", resp.ID)
			}
			if len(resp.Data) != 1 || resp.Data[0].URL != "https://storage.example.com/v1/x" || resp.OutputFormat != "png" {
				t.Errorf("image not mapped: %+v", resp.Data)
			}
			if resp.Usage == nil || resp.Usage.OutputTokens != 4175 || resp.Usage.TotalTokens != 4175 || resp.Usage.Cost == nil || resp.Usage.Cost.TotalCost != 0.04 {
				t.Errorf("usage not mapped: %+v", resp.Usage)
			}
		})
	}

	t.Run("absent header leaves the id empty", func(t *testing.T) {
		var calls []capturedImageCall
		server := imageServer(t, http.StatusOK, docsExample, &calls)
		resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(imageTestContext(), imageTestKey, newImageRequest(fluxModel, nil))
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
		}
		if resp.ID != "" {
			t.Errorf("expected no id, got %q", resp.ID)
		}
	})
}

// TestImageGeneration_RawRequestAndResponse covers the send-back-raw options the logging and
// debugging paths rely on.
func TestImageGeneration_RawRequestAndResponse(t *testing.T) {
	var calls []capturedImageCall
	server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)
	ctx := imageTestContext()
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawRequest, true)
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, true)

	resp, bifrostErr := newImageTestProvider(server.URL).ImageGeneration(ctx, imageTestKey, newImageRequest(fluxModel, nil))
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	if resp.ExtraFields.RawRequest == nil || resp.ExtraFields.RawResponse == nil {
		t.Errorf("raw request/response not returned: %+v", resp.ExtraFields)
	}
}

// TestImageGeneration_StreamAndEditStayUnsupported pins what this provider does not do: the
// images endpoint streams a different event shape and takes edits as input_references, neither
// of which this change wires up, so they must keep failing as unsupported rather than being
// sent to a generation call.
func TestImageGeneration_StreamAndEditStayUnsupported(t *testing.T) {
	var calls []capturedImageCall
	server := imageServer(t, http.StatusOK, imageB64ResponseBody, &calls)
	provider := newImageTestProvider(server.URL)

	if _, bifrostErr := provider.ImageGenerationStream(imageTestContext(), nil, nil, imageTestKey, newImageRequest(fluxModel, nil)); bifrostErr == nil {
		t.Error("ImageGenerationStream should be unsupported")
	}
	if _, bifrostErr := provider.ImageEdit(imageTestContext(), imageTestKey, &schemas.BifrostImageEditRequest{Model: fluxModel}); bifrostErr == nil {
		t.Error("ImageEdit should be unsupported")
	}
	if len(calls) != 0 {
		t.Errorf("unsupported operations must not call OpenRouter, got %d calls", len(calls))
	}
}

// The image-generation request path is new (the operation was unsupported before), so there is no
// earlier measurement to compare against; these record the cost of the conversion and of a full
// call against a local server. Run with:
//
//	go test ./providers/openrouter/ -run '^$' -bench ImageGeneration -benchmem
func BenchmarkToOpenRouterImageGenerationRequest(b *testing.B) {
	request := newImageRequest(fluxModel, &schemas.ImageGenerationParameters{
		N:              schemas.Ptr(2),
		Size:           schemas.Ptr("1k"),
		AspectRatio:    schemas.Ptr("16:9"),
		Quality:        schemas.Ptr("high"),
		OutputFormat:   schemas.Ptr("webp"),
		ResponseFormat: schemas.Ptr("url"),
		Seed:           schemas.Ptr(42),
		InputImages:    []string{"https://example.com/ref.png", "data:image/png;base64,AAAA"},
	})
	b.ReportAllocs()
	for b.Loop() {
		if _, err := openrouter.ToOpenRouterImageGenerationRequest(request); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkToBifrostImageGenerationResponse(b *testing.B) {
	var response openrouter.OpenRouterImageGenerationResponse
	if err := json.Unmarshal([]byte(imageB64ResponseBody), &response); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if response.ToBifrostImageGenerationResponse() == nil {
			b.Fatal("nil response")
		}
	}
}

func BenchmarkImageGeneration(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, imageB64ResponseBody)
	}))
	defer server.Close()
	provider := newImageTestProvider(server.URL)
	request := newImageRequest(fluxModel, &schemas.ImageGenerationParameters{Size: schemas.Ptr("1K")})
	b.ReportAllocs()
	for b.Loop() {
		if _, bifrostErr := provider.ImageGeneration(imageTestContext(), imageTestKey, request); bifrostErr != nil {
			b.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
		}
	}
}
