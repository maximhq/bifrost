package integrations

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/vertex"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// TestRewriteGenAIRawRequestBodyRedactsOnlyContentFields verifies Gemini redaction covers native text, function-call argument values, and function-result values without touching metadata.
func TestRewriteGenAIRawRequestBodyRedactsOnlyContentFields(t *testing.T) {
	rawBody := []byte(`{
		"systemInstruction":{"parts":[{"text":"system alice@example.com"}]},
		"contents":[
			{"role":"user","parts":[{"text":"first alice@example.com"}]},
			{"role":"model","parts":[
				{"thought":true,"text":"reason alice@example.com","thoughtSignature":"alice@example.com"},
				{"functionCall":{"name":"lookup","args":{"email":"alice@example.com"}}}
			]},
			{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"output":"tool alice@example.com","nested.value":{"contact:key":"alice@example.com"}}}}]}
		],
		"instances":[{"prompt":"image alice@example.com"}],
		"labels":{"owner":"alice@example.com"},
		"tools":[{"functionDeclarations":[{"name":"lookup","description":"alice@example.com"}]}]
	}`)

	got, err := rewriteGenAIRawRequestBody(rawBody, map[string]string{"alice@example.com": "[EMAIL]"})
	require.NoError(t, err)

	redactedPaths := []string{
		"systemInstruction.parts.0.text",
		"contents.0.parts.0.text",
		"contents.1.parts.0.text",
		"contents.1.parts.1.functionCall.args.email",
		"contents.2.parts.0.functionResponse.response.output",
		`contents.2.parts.0.functionResponse.response.nested\.value.contact:key`,
		"instances.0.prompt",
	}
	for _, path := range redactedPaths {
		value := gjson.GetBytes(got, path).String()
		assert.NotContains(t, value, "alice@example.com", path)
		assert.Contains(t, value, "[EMAIL]", path)
	}

	untouchedPaths := []string{
		"contents.1.parts.0.thoughtSignature",
		"labels.owner",
		"tools.0.functionDeclarations.0.description",
	}
	for _, path := range untouchedPaths {
		assert.Equal(t, "alice@example.com", gjson.GetBytes(got, path).String(), path)
	}
	assert.True(t, strings.Contains(string(got), `"labels":{"owner":"alice@example.com"}`))
}

// TestRewriteGenAIRawRequestBodySupportsCountTokensEnvelope verifies both documented envelope spelling and snake-case system instructions use the same content allowlist.
func TestRewriteGenAIRawRequestBodySupportsCountTokensEnvelope(t *testing.T) {
	rawBody := []byte(`{"generate_content_request":{"system_instruction":{"parts":[{"text":"system alice@example.com"}]},"contents":[{"parts":[{"text":"user alice@example.com"}]}]}}`)

	got, err := rewriteGenAIRawRequestBody(rawBody, map[string]string{"alice@example.com": "[EMAIL]"})
	require.NoError(t, err)
	assert.Equal(t, "system [EMAIL]", gjson.GetBytes(got, "generate_content_request.system_instruction.parts.0.text").String())
	assert.Equal(t, "user [EMAIL]", gjson.GetBytes(got, "generate_content_request.contents.0.parts.0.text").String())
}

// TestRewriteGenAIRawRequestBodyRejectsUnmappedLiteral verifies a normalized runtime mutation cannot silently leave Gemini content unredacted.
func TestRewriteGenAIRawRequestBodyRejectsUnmappedLiteral(t *testing.T) {
	_, err := rewriteGenAIRawRequestBody(
		[]byte(`{"contents":[{"parts":[{"text":"hello"}]}]}`),
		map[string]string{"alice@example.com": "[EMAIL]"},
	)
	require.Error(t, err)
}

// TestRewriteGenAIRawRequestBodyMatchesEscapedArgumentLiterals verifies a literal cut from escaped argument JSON text
// redacts the decoded function-call argument value it stands for, keeping argument keys and other values.
func TestRewriteGenAIRawRequestBodyMatchesEscapedArgumentLiterals(t *testing.T) {
	got, err := rewriteGenAIRawRequestBody(
		[]byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"write","args":{"path":"key.pem","content":"head\nkey line one\nkey line two\ntail","mode":420}}}]}]}`),
		map[string]string{`key line one\nkey line two`: "[SECRET]"},
	)
	require.NoError(t, err)
	args := gjson.GetBytes(got, "contents.0.parts.0.functionCall.args")
	assert.Equal(t, "head\n[SECRET]\ntail", args.Get("content").String())
	assert.Equal(t, "key.pem", args.Get("path").String())
	assert.Equal(t, int64(420), args.Get("mode").Int())
}

// TestRewriteGenAIRawRequestBodyRedactsStreamedArgumentPieces verifies a streamed call's partialArgs string values are
// redacted like whole args, and a value split over two pieces fails closed instead of going out unredacted.
func TestRewriteGenAIRawRequestBodyRedactsStreamedArgumentPieces(t *testing.T) {
	got, err := rewriteGenAIRawRequestBody([]byte(`{"contents":[
		{"role":"user","parts":[{"text":"email alice@example.com"}]},
		{"role":"model","parts":[{"functionCall":{"name":"lookup","id":"c1","willContinue":true}}]},
		{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.email","stringValue":"to alice@example.com","willContinue":true},{"jsonPath":"$.email","stringValue":""},{"jsonPath":"$.limit","numberValue":3}],"willContinue":true}}]},
		{"role":"model","parts":[{"functionCall":{}}]}
	]}`), map[string]string{"alice@example.com": "[EMAIL]"})
	require.NoError(t, err)
	assert.NotContains(t, string(got), "alice@example.com")
	assert.Equal(t, "email [EMAIL]", gjson.GetBytes(got, "contents.0.parts.0.text").String())
	pieces := gjson.GetBytes(got, "contents.2.parts.0.functionCall.partialArgs")
	assert.Equal(t, "to [EMAIL]", pieces.Get("0.stringValue").String())
	assert.Equal(t, "$.email", pieces.Get("0.jsonPath").String())
	assert.Equal(t, int64(3), pieces.Get("2.numberValue").Int())

	_, err = rewriteGenAIRawRequestBody(
		[]byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"lookup","partialArgs":[{"jsonPath":"$.email","stringValue":"alice@exa","willContinue":true},{"jsonPath":"$.email","stringValue":"mple.com"}],"willContinue":true}}]}]}`),
		map[string]string{"alice@example.com": "[EMAIL]"},
	)
	var notFound *schemas.RawRequestLiteralsNotFoundError
	require.ErrorAs(t, err, &notFound)
}

// BenchmarkRewriteGenAIRawRequestBodyStreamedHistory measures the rewrite over a long streamed call replayed one chunk
// per content, where only the user text holds the literal.
func BenchmarkRewriteGenAIRawRequestBodyStreamedHistory(b *testing.B) {
	chunk := `,{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":"Lighthouses guide ships past the rocks. ","willContinue":true}],"willContinue":true}}]}`
	for _, tc := range []struct {
		name   string
		pieces int
	}{{"100 pieces", 100}, {"1000 pieces", 1000}} {
		body := `{"contents":[{"role":"user","parts":[{"text":"write to alice@example.com"}]},{"role":"model","parts":[{"functionCall":{"name":"write_file","id":"c1","willContinue":true}}]}` +
			strings.Repeat(chunk, tc.pieces) + `,{"role":"model","parts":[{"functionCall":{}}]}]}`
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := rewriteGenAIRawRequestBody([]byte(body), map[string]string{"alice@example.com": "[EMAIL]"}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestRewriteGenAIRawRequestBodyRejectsSensitiveObjectKeys verifies unsupported key mutation fails closed inside a function-result subtree.
func TestRewriteGenAIRawRequestBodyRejectsSensitiveObjectKeys(t *testing.T) {
	_, err := rewriteGenAIRawRequestBody(
		[]byte(`{"contents":[{"parts":[{"functionResponse":{"response":{"alice@example.com":"value"}}}]}]}`),
		map[string]string{"alice@example.com": "[EMAIL]"},
	)
	require.ErrorContains(t, err, "unsupported JSON object key")
}

func TestCreateGenAIRerankRouteConfig(t *testing.T) {
	route := createGenAIRerankRouteConfig("/genai")

	assert.Equal(t, "/genai/v1/rank", route.Path)
	assert.Equal(t, "POST", route.Method)
	assert.Equal(t, RouteConfigTypeGenAI, route.Type)
	assert.NotNil(t, route.GetHTTPRequestType)
	assert.Equal(t, schemas.RerankRequest, route.GetHTTPRequestType(nil))
	assert.NotNil(t, route.GetRequestTypeInstance)
	assert.NotNil(t, route.RequestConverter)
	assert.NotNil(t, route.RerankResponseConverter)
	assert.NotNil(t, route.ErrorConverter)
	// The route resolves x-model-provider so it can be served cross-provider.
	assert.NotNil(t, route.PreCallback)

	// Verify request instance type
	reqInstance := route.GetRequestTypeInstance(context.Background())
	_, ok := reqInstance.(*vertex.VertexRankRequest)
	assert.True(t, ok, "GetRequestTypeInstance should return *vertex.VertexRankRequest")
}

func TestCreateGenAIRouteConfigsIncludesRerank(t *testing.T) {
	routes := CreateGenAIRouteConfigs("/genai")

	found := false
	for _, route := range routes {
		if route.Path == "/genai/v1/rank" && route.Method == "POST" {
			found = true
			break
		}
	}
	assert.True(t, found, "expected rerank route in genai route configs")
}

func findGenAIRouteForTest(t *testing.T, routes []RouteConfig, path, method string) RouteConfig {
	t.Helper()
	for _, route := range routes {
		if route.Path == path && route.Method == method {
			return route
		}
	}
	t.Fatalf("route %s %s not found", method, path)
	return RouteConfig{}
}

func TestGenAISpeechStreamResponseConverter(t *testing.T) {
	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	require.NotNil(t, route.StreamConfig)
	require.NotNil(t, route.StreamConfig.SpeechStreamResponseConverter)

	audio := []byte{0x01, 0x02, 0x03, 0x04}
	_, converted, err := route.StreamConfig.SpeechStreamResponseConverter(nil, &schemas.BifrostSpeechStreamResponse{
		Type:  schemas.SpeechStreamResponseTypeDelta,
		Audio: audio,
		ExtraFields: schemas.BifrostResponseExtraFields{
			RoutingInfo: schemas.RoutingInfo{Provider: schemas.Gemini},
		},
	})
	require.NoError(t, err)

	response, ok := converted.(*gemini.GenerateContentResponse)
	require.True(t, ok)
	require.Len(t, response.Candidates, 1)
	require.NotNil(t, response.Candidates[0].Content)
	require.Len(t, response.Candidates[0].Content.Parts, 1)
	require.NotNil(t, response.Candidates[0].Content.Parts[0].InlineData)
	assert.Equal(t, base64.StdEncoding.EncodeToString(audio), response.Candidates[0].Content.Parts[0].InlineData.Data)
	assert.Equal(t, "audio/L16;codec=pcm;rate=24000", response.Candidates[0].Content.Parts[0].InlineData.MIMEType)
}

func TestGenAISpeechStreamDoneResponseIncludesUsageAndFinishReason(t *testing.T) {
	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	_, converted, err := route.StreamConfig.SpeechStreamResponseConverter(nil, &schemas.BifrostSpeechStreamResponse{
		Type: schemas.SpeechStreamResponseTypeDone,
		Usage: &schemas.SpeechUsage{
			InputTokens:  3,
			OutputTokens: 5,
			TotalTokens:  8,
		},
	})
	require.NoError(t, err)

	response := converted.(*gemini.GenerateContentResponse)
	require.Len(t, response.Candidates, 1)
	assert.Equal(t, gemini.FinishReasonStop, response.Candidates[0].FinishReason)
	require.NotNil(t, response.UsageMetadata)
	assert.Equal(t, int32(3), response.UsageMetadata.PromptTokenCount)
	assert.Equal(t, int32(5), response.UsageMetadata.CandidatesTokenCount)
	assert.Equal(t, int32(8), response.UsageMetadata.TotalTokenCount)
}

func TestGenAICamelCaseSpeechVoiceSurvivesConversion(t *testing.T) {
	rawBody := []byte(`{
		"contents":[{"role":"user","parts":[{"text":"hello"}]}],
		"generationConfig":{
			"responseModalities":["AUDIO"],
			"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"alloy"}}}
		}
	}`)
	requestCtx := &fasthttp.RequestCtx{}
	requestCtx.SetUserValue("model", "gpt-4o-mini-tts:streamGenerateContent")
	requestCtx.Request.Header.Set("x-model-provider", "openai")
	requestCtx.Request.SetBody(rawBody)
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	geminiReq := &gemini.GeminiGenerationRequest{}
	require.NoError(t, sonic.Unmarshal(rawBody, geminiReq))
	require.NoError(t, extractAndSetModelAndRequestType(requestCtx, bifrostCtx, geminiReq))

	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	converted, err := route.RequestConverter(bifrostCtx, geminiReq)
	require.NoError(t, err)
	require.NotNil(t, converted.SpeechRequest)
	require.NotNil(t, converted.SpeechRequest.Params)
	require.NotNil(t, converted.SpeechRequest.Params.VoiceConfig)
	require.NotNil(t, converted.SpeechRequest.Params.VoiceConfig.Voice)
	assert.Equal(t, "alloy", *converted.SpeechRequest.Params.VoiceConfig.Voice)
}

// TestGenAISpeechReachesVertexChirp pins that a GenAI SDK speech request for Vertex's Chirp 3 HD keeps its
// voice and language through the route, builds a Cloud Text-to-Speech request, and comes back as inline audio.
func TestGenAISpeechReachesVertexChirp(t *testing.T) {
	for name, speechConfig := range map[string]string{
		"camelCase":  `{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"hi-IN-Chirp3-HD-Erinome"}},"languageCode":"hi-IN"}`,
		"snake_case": `{"voice_config":{"prebuilt_voice_config":{"voice_name":"hi-IN-Chirp3-HD-Erinome"}},"language_code":"hi-IN"}`,
	} {
		t.Run(name, func(t *testing.T) {
			rawBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"नमस्ते"}]}],"generationConfig":{"responseModalities":["AUDIO"],"speechConfig":` + speechConfig + `}}`)
			requestCtx := &fasthttp.RequestCtx{}
			requestCtx.SetUserValue("model", "vertex/chirp-3-hd:generateContent")
			requestCtx.Request.SetBody(rawBody)
			bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			geminiReq := &gemini.GeminiGenerationRequest{}
			require.NoError(t, sonic.Unmarshal(rawBody, geminiReq))
			require.NoError(t, extractAndSetModelAndRequestType(requestCtx, bifrostCtx, geminiReq))

			route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
			converted, err := route.RequestConverter(bifrostCtx, geminiReq)
			require.NoError(t, err)
			speech := converted.SpeechRequest
			require.NotNil(t, speech)
			assert.Equal(t, schemas.Vertex, speech.Provider)
			assert.Equal(t, "chirp-3-hd", speech.Model)
			require.NotNil(t, speech.Params.LanguageCode)
			assert.Equal(t, "hi-IN", *speech.Params.LanguageCode)

			request, err := vertex.ToVertexSpeechRequest(speech)
			require.NoError(t, err)
			assert.Equal(t, "hi-IN", request.Voice.LanguageCode)
			assert.Equal(t, "hi-IN-Chirp3-HD-Erinome", request.Voice.Name)
			assert.Equal(t, "MP3", request.AudioConfig.AudioEncoding)

			response, err := route.SpeechResponseConverter(bifrostCtx, &schemas.BifrostSpeechResponse{Audio: []byte("ID3\x04\x00chirp-mp3-frames")})
			require.NoError(t, err)
			encoded, err := sonic.Marshal(response)
			require.NoError(t, err)
			assert.Equal(t, "audio/mp3", gjson.GetBytes(encoded, "candidates.0.content.parts.0.inlineData.mimeType").String())
			assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("ID3\x04\x00chirp-mp3-frames")), gjson.GetBytes(encoded, "candidates.0.content.parts.0.inlineData.data").String())
		})
	}
}

func TestExtractAndSetModelAndRequestTypePreservesRawBodyForGenerateContent(t *testing.T) {
	rawBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"responseJsonSchema":{"type":"object","properties":{"b":{"type":"string"},"a":{"type":"string"}}}}}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("model", "gemini-2.5-flash:generateContent")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("x-model-provider", "gemini")
	ctx.Request.SetBody(rawBody)

	req := &gemini.GeminiGenerationRequest{}
	require.NoError(t, sonic.Unmarshal(rawBody, req))
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	err := extractAndSetModelAndRequestType(ctx, bifrostCtx, req)
	require.NoError(t, err)

	assert.Equal(t, true, bifrostCtx.Value(schemas.BifrostContextKeyUseRawRequestBody))
	assert.Equal(t, rawBody, bifrostCtx.Value(genAIRawRequestBodyContextKey))
	_, hasRewriter := bifrostCtx.Value(schemas.BifrostContextKeyRawRequestBodyTextRewriter).(schemas.RawRequestBodyTextRewriter)
	assert.True(t, hasRewriter)
}

func TestExtractAndSetModelAndRequestTypeNoRawPassthroughWithoutExplicitGemini(t *testing.T) {
	// A bare model with no gemini/ prefix and no x-model-provider header may
	// resolve to Vertex (or another provider) downstream, so the raw-body
	// passthrough must not engage on the silent Gemini default.
	rawBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("model", "gemini-2.5-flash:generateContent")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.SetBody(rawBody)

	req := &gemini.GeminiGenerationRequest{}
	require.NoError(t, sonic.Unmarshal(rawBody, req))
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	err := extractAndSetModelAndRequestType(ctx, bifrostCtx, req)
	require.NoError(t, err)

	assert.Nil(t, bifrostCtx.Value(schemas.BifrostContextKeyUseRawRequestBody))
	assert.Nil(t, bifrostCtx.Value(genAIRawRequestBodyContextKey))
	assert.Nil(t, bifrostCtx.Value(schemas.BifrostContextKeyRawRequestBodyTextRewriter))
}

func TestExtractAndSetModelAndRequestTypeDoesNotRawPassthroughEmbedding(t *testing.T) {
	rawBody := []byte(`{"content":{"parts":[{"text":"hello"}]}}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("model", "gemini-embedding-001:embedContent")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.SetBody(rawBody)

	req := &gemini.GeminiEmbeddingRequest{}
	require.NoError(t, sonic.Unmarshal(rawBody, req))
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	err := extractAndSetModelAndRequestType(ctx, bifrostCtx, req)
	require.NoError(t, err)

	assert.Nil(t, bifrostCtx.Value(schemas.BifrostContextKeyUseRawRequestBody))
	assert.Nil(t, bifrostCtx.Value(genAIRawRequestBodyContextKey))
}

func TestExtractAndSetModelAndRequestTypeDetectsImageEditAtAnyPartPosition(t *testing.T) {
	textPart := `{"text":"change only the red area to black"}`
	imagePart := `{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="}}`
	cases := map[string]string{
		"image first": imagePart + "," + textPart,
		"text first":  textPart + "," + imagePart,
	}

	for name, parts := range cases {
		t.Run(name, func(t *testing.T) {
			rawBody := []byte(`{"contents":[{"role":"user","parts":[` + parts + `]}],"generationConfig":{"responseModalities":["IMAGE"]}}`)
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue("model", "vertex/gemini-3-pro-image:generateContent")
			ctx.Request.Header.SetMethod("POST")
			ctx.Request.SetBody(rawBody)

			_, reqType := extractModelAndRequestType(ctx)
			assert.Equal(t, schemas.ImageEditRequest, reqType)

			req := &gemini.GeminiGenerationRequest{}
			require.NoError(t, sonic.Unmarshal(rawBody, req))
			bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

			require.NoError(t, extractAndSetModelAndRequestType(ctx, bifrostCtx, req))
			assert.True(t, req.IsImageEdit)
			assert.False(t, req.IsImageGeneration)

			editReq := req.ToBifrostImageEditRequest(bifrostCtx)
			require.NotNil(t, editReq)
			assert.Equal(t, "change only the red area to black", editReq.Input.Prompt)
			assert.Len(t, editReq.Input.Images, 1)
		})
	}
}

// TestExtractAndSetModelAndRequestTypeAudioFileDataIsNotTranscription pins that an audio
// fileData part routes to Responses (which carries the URI), while inline audio stays transcription.
func TestExtractAndSetModelAndRequestTypeAudioFileDataIsNotTranscription(t *testing.T) {
	cases := []struct {
		name     string
		part     string
		wantType schemas.RequestType
	}{
		{"fileData audio", `{"fileData":{"fileUri":"https://example.com/clip.m4a","mimeType":"audio/mp4"}}`, schemas.ResponsesRequest},
		{"inlineData audio", `{"inlineData":{"mimeType":"audio/wav","data":"UklGRg=="}}`, schemas.TranscriptionRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawBody := []byte(`{"contents":[{"role":"user","parts":[` + tc.part + `,{"text":"Describe this."}]}]}`)
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue("model", "gemini/gemini-3.8-flash:generateContent")
			ctx.Request.Header.SetMethod("POST")
			ctx.Request.SetBody(rawBody)

			_, reqType := extractModelAndRequestType(ctx)
			assert.Equal(t, tc.wantType, reqType)

			req := &gemini.GeminiGenerationRequest{}
			require.NoError(t, sonic.Unmarshal(rawBody, req))
			bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

			require.NoError(t, extractAndSetModelAndRequestType(ctx, bifrostCtx, req))
			assert.Equal(t, tc.wantType == schemas.TranscriptionRequest, req.IsTranscription)
			if tc.wantType != schemas.ResponsesRequest {
				return
			}

			responsesReq := req.ToBifrostResponsesRequest(bifrostCtx)
			require.NotNil(t, responsesReq)
			var file *schemas.ResponsesInputMessageContentBlockFile
			for _, msg := range responsesReq.Input {
				if msg.Content == nil {
					continue
				}
				for _, block := range msg.Content.ContentBlocks {
					if block.ResponsesInputMessageContentBlockFile != nil {
						file = block.ResponsesInputMessageContentBlockFile
					}
				}
			}
			require.NotNil(t, file, "audio fileData must reach the Responses request as a file block")
			require.NotNil(t, file.FileURL)
			assert.Equal(t, "https://example.com/clip.m4a", *file.FileURL)
			require.NotNil(t, file.FileType)
			assert.Equal(t, "audio/mp4", *file.FileType)

			geminiOut, err := gemini.ToGeminiResponsesRequest(bifrostCtx, responsesReq)
			require.NoError(t, err)
			var outFile *gemini.FileData
			for _, content := range geminiOut.Contents {
				for _, part := range content.Parts {
					if part != nil && part.FileData != nil {
						outFile = part.FileData
					}
				}
			}
			require.NotNil(t, outFile, "Gemini egress must carry the audio as fileData")
			assert.Equal(t, "https://example.com/clip.m4a", outFile.FileURI)
			assert.Equal(t, "audio/mp4", outFile.MIMEType)
		})
	}
}

func TestGenAIBatchCreateConverterCarriesRawBody(t *testing.T) {
	rawBody := []byte(`{"batch":{"inputConfig":{"requests":{"requests":[{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"temperature":0.2}},"metadata":{"key":"req-1"}}]}}}}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("model", "gemini-2.5-flash:batchGenerateContent")
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.Header.Set("x-model-provider", "gemini")
	ctx.Request.SetBody(rawBody)

	req := &gemini.GeminiBatchCreateRequest{}
	require.NoError(t, sonic.Unmarshal(rawBody, req))
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	require.NoError(t, extractAndSetModelAndRequestType(ctx, bifrostCtx, req))

	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	batchReq, err := route.BatchRequestConverter(bifrostCtx, req)
	require.NoError(t, err)
	require.NotNil(t, batchReq)
	require.NotNil(t, batchReq.CreateRequest)

	assert.Equal(t, rawBody, batchReq.CreateRequest.RawRequestBody)
	assert.Equal(t, true, bifrostCtx.Value(schemas.BifrostContextKeyUseRawRequestBody))
}

// TestGenAIBatchCreateConverterCarriesDisplayNameAndInlineTools verifies the typed batch
// create path (used when the request is not an explicit-gemini raw passthrough) carries the
// batch display name and every modeled inline-request field (tools, cachedContent) through.
func TestGenAIBatchCreateConverterCarriesDisplayNameAndInlineTools(t *testing.T) {
	rawBody := []byte(`{"batch":{"displayName":"my-batch","inputConfig":{"requests":{"requests":[{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"get_weather"}]}],"cachedContent":"cachedContents/abc"},"metadata":{"key":"req-1"}}]}}}}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("model", "gemini-2.5-flash:batchGenerateContent")
	ctx.Request.Header.SetMethod("POST")
	// No x-model-provider header, so the typed path (not raw passthrough) is exercised.
	ctx.Request.SetBody(rawBody)

	req := &gemini.GeminiBatchCreateRequest{}
	require.NoError(t, sonic.Unmarshal(rawBody, req))
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	require.NoError(t, extractAndSetModelAndRequestType(ctx, bifrostCtx, req))

	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	batchReq, err := route.BatchRequestConverter(bifrostCtx, req)
	require.NoError(t, err)
	require.NotNil(t, batchReq.CreateRequest)

	// #2: batch display name carried through.
	require.NotNil(t, batchReq.CreateRequest.DisplayName)
	assert.Equal(t, "my-batch", *batchReq.CreateRequest.DisplayName)

	// #3: inline tools + cachedContent survive (not dropped by the converter).
	require.Len(t, batchReq.CreateRequest.Requests, 1)
	body := batchReq.CreateRequest.Requests[0].Body
	assert.Contains(t, body, "tools")
	assert.Equal(t, "cachedContents/abc", body["cachedContent"])
	assert.Equal(t, "req-1", batchReq.CreateRequest.Requests[0].CustomID)
}

func TestGenAICachedContentCreateParserRejectsNonStringScalars(t *testing.T) {
	rawBody := []byte(`{"model":123,"ttl":3600}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.SetBody(rawBody)

	route := findGenAIRouteForTest(t, CreateGenAICachedContentRouteConfigs("/genai", nil), "/genai/v1beta/cachedContents", "POST")
	req := route.GetRequestTypeInstance(context.Background())

	err := route.RequestParser(ctx, req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "model must be a string")
}

func TestGenAICachedContentCreateParserCarriesRawBody(t *testing.T) {
	rawBody := []byte(`{"model":"models/gemini-2.5-flash","contents":[{"role":"user","parts":[{"text":"alpha"}]}],"tools":[{"functionDeclarations":[{"name":"lookup","parametersJsonSchema":{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"string"}}}}]}],"ttl":"3600s"}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.SetBody(rawBody)

	route := findGenAIRouteForTest(t, CreateGenAICachedContentRouteConfigs("/genai", nil), "/genai/v1beta/cachedContents", "POST")
	req := route.GetRequestTypeInstance(context.Background())
	require.NoError(t, route.RequestParser(ctx, req))

	createReq := req.(*schemas.BifrostCachedContentCreateRequest)
	assert.Equal(t, rawBody, createReq.RawRequestBody)
	assert.Equal(t, "gemini-2.5-flash", createReq.Model)
	require.NotNil(t, createReq.TTL)
	assert.Equal(t, "3600s", *createReq.TTL)

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	converted, err := route.CachedContentRequestConverter(bifrostCtx, req)
	require.NoError(t, err)
	require.NotNil(t, converted)
	assert.Equal(t, true, bifrostCtx.Value(schemas.BifrostContextKeyUseRawRequestBody))
	assert.NotNil(t, bifrostCtx.Value(schemas.BifrostContextKeyRawRequestBodyTextRewriter), "the raw body is forwarded with a rewriter, so redaction can reach it")
}

func TestCreateGenAIRouteConfigsIncludesRerankForCompositePrefixes(t *testing.T) {
	prefixes := []string{"/litellm", "/langchain", "/pydanticai"}

	for _, prefix := range prefixes {
		routes := CreateGenAIRouteConfigs(prefix)
		found := false
		for _, route := range routes {
			if route.Path == prefix+"/v1/rank" && route.Method == "POST" {
				found = true
				break
			}
		}
		assert.Truef(t, found, "expected rerank route for prefix %s", prefix)
	}
}

func TestGenAIRerankRequestConverter(t *testing.T) {
	route := createGenAIRerankRouteConfig("/genai")
	require.NotNil(t, route.RequestConverter)

	model := "semantic-ranker-default@latest"
	topN := 2
	content1 := "Paris is capital of France"
	content2 := "Berlin is capital of Germany"
	req := &vertex.VertexRankRequest{
		Model: &model,
		Query: "capital of france",
		Records: []vertex.VertexRankRecord{
			{ID: "rec-1", Content: &content1},
			{ID: "rec-2", Content: &content2},
		},
		TopN: &topN,
	}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := route.RequestConverter(bifrostCtx, req)
	require.NoError(t, err)
	require.NotNil(t, bifrostReq)
	require.NotNil(t, bifrostReq.RerankRequest)
	// Provider resolution is deferred to the route header and the modelcatalogresolver plugin.
	assert.Equal(t, schemas.ModelProvider(""), bifrostReq.RerankRequest.Provider)
	assert.Equal(t, "semantic-ranker-default@latest", bifrostReq.RerankRequest.Model)
	assert.Equal(t, "capital of france", bifrostReq.RerankRequest.Query)
	require.Len(t, bifrostReq.RerankRequest.Documents, 2)
	assert.Equal(t, "Paris is capital of France", bifrostReq.RerankRequest.Documents[0].Text)
	assert.Equal(t, "Berlin is capital of Germany", bifrostReq.RerankRequest.Documents[1].Text)
	require.NotNil(t, bifrostReq.RerankRequest.Params)
	require.NotNil(t, bifrostReq.RerankRequest.Params.TopN)
	assert.Equal(t, 2, *bifrostReq.RerankRequest.Params.TopN)
}

func TestGenAIRerankResponseConverterRestoresCallerRecordIDs(t *testing.T) {
	route := createGenAIRerankRouteConfig("/genai")
	require.NotNil(t, route.RerankResponseConverter)

	resp := &schemas.BifrostRerankResponse{
		Results: []schemas.RerankResult{
			{Index: 1, RelevanceScore: 0.88, Document: &schemas.RerankDocument{
				ID: new("doc-paris"), Text: "Paris is capital of France", Meta: map[string]interface{}{"title": "Paris"},
			}},
			{Index: 0, RelevanceScore: 0.12, Document: &schemas.RerankDocument{
				ID: new("doc-berlin"), Text: "Berlin is capital of Germany",
			}},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{
			Provider: schemas.Vertex,
			// Raw carries synthetic idx:N record IDs, so it must never be returned.
			RawResponse: map[string]interface{}{"records": []interface{}{map[string]interface{}{"id": "idx:1"}}},
		},
	}

	converted, err := route.RerankResponseConverter(nil, resp)
	require.NoError(t, err)

	rankResp, ok := converted.(*vertex.VertexRankResponse)
	require.True(t, ok, "converter should emit *vertex.VertexRankResponse")
	require.Len(t, rankResp.Records, 2)
	assert.Equal(t, "doc-paris", rankResp.Records[0].ID)
	assert.InDelta(t, 0.88, rankResp.Records[0].Score, 1e-9)
	require.NotNil(t, rankResp.Records[0].Content)
	assert.Equal(t, "Paris is capital of France", *rankResp.Records[0].Content)
	require.NotNil(t, rankResp.Records[0].Title)
	assert.Equal(t, "Paris", *rankResp.Records[0].Title)
	assert.Equal(t, "doc-berlin", rankResp.Records[1].ID)
	assert.Nil(t, rankResp.Records[1].Title)
}

func TestGenAIRerankRequestConverterRequestsDocuments(t *testing.T) {
	route := createGenAIRerankRouteConfig("/genai")
	require.NotNil(t, route.RequestConverter)

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := route.RequestConverter(bifrostCtx, &vertex.VertexRankRequest{
		Query:   "capital of france",
		Records: []vertex.VertexRankRecord{{ID: "doc-paris", Content: new("Paris is capital of France")}},
	})
	require.NoError(t, err)
	require.NotNil(t, bifrostReq.RerankRequest)
	require.NotNil(t, bifrostReq.RerankRequest.Params)
	// Ranked records are keyed by caller record ID, which only the document carries.
	require.NotNil(t, bifrostReq.RerankRequest.Params.ReturnDocuments)
	assert.True(t, *bifrostReq.RerankRequest.Params.ReturnDocuments)
}

func TestCreateGenAIRouteConfigsIncludesModelMetadataRoute(t *testing.T) {
	routes := CreateGenAIRouteConfigs("/genai")

	found := false
	for _, route := range routes {
		if route.Path == "/genai/v1beta/models/{model}" && route.Method == "GET" {
			found = true
			assert.Equal(t, schemas.ListModelsRequest, route.GetHTTPRequestType(nil))
			require.NotNil(t, route.PreCallback)
			require.NotNil(t, route.ListModelsResponseConverter)
			break
		}
	}

	assert.True(t, found, "expected model metadata route in genai route configs")
}

func TestExtractGeminiModelMetadataParams(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("model", "models/gemini-3-pro-preview")

	listReq := &schemas.BifrostListModelsRequest{}
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	err := extractGeminiModelMetadataParams(ctx, bifrostCtx, listReq)
	require.NoError(t, err)
	assert.Equal(t, schemas.Gemini, listReq.Provider)
	assert.Equal(t, "/models/gemini-3-pro-preview", bifrostCtx.Value(schemas.BifrostContextKeyURLPath))
	assert.Equal(t, "gemini-3-pro-preview", bifrostCtx.Value(requestedGeminiModelMetadataContextKey))
}

func TestConvertGeminiModelMetadataResponse(t *testing.T) {
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostCtx.SetValue(requestedGeminiModelMetadataContextKey, "gemini-2.5-pro")

	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{{ID: "gemini/gemini-2.5-pro", Name: schemas.Ptr("Gemini 2.5 Pro")}},
	}

	converted, err := convertGeminiModelMetadataResponse(bifrostCtx, resp)
	require.NoError(t, err)

	model, ok := converted.(gemini.GeminiModel)
	require.True(t, ok, "expected gemini.GeminiModel")
	assert.Equal(t, "models/gemini-2.5-pro", model.Name)
	assert.Equal(t, "Gemini 2.5 Pro", model.DisplayName)
}

func TestConvertGeminiModelMetadataResponse_MatchesRequestedModelNotFirst(t *testing.T) {
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostCtx.SetValue(requestedGeminiModelMetadataContextKey, "gemini-3-pro-preview")

	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "gemini/gemini-1.5-pro", Name: schemas.Ptr("Gemini 1.5 Pro")},
			{ID: "gemini/gemini-3-pro-preview", Name: schemas.Ptr("Gemini 3 Pro Preview")},
		},
	}

	converted, err := convertGeminiModelMetadataResponse(bifrostCtx, resp)
	require.NoError(t, err)

	model, ok := converted.(gemini.GeminiModel)
	require.True(t, ok, "expected gemini.GeminiModel")
	assert.Equal(t, "models/gemini-3-pro-preview", model.Name)
	assert.Equal(t, "Gemini 3 Pro Preview", model.DisplayName)
}

func TestConvertGeminiModelMetadataResponse_EmptyReturnsMinimalModel(t *testing.T) {
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostCtx.SetValue(requestedGeminiModelMetadataContextKey, "gemini-3-pro-preview")

	converted, err := convertGeminiModelMetadataResponse(bifrostCtx, &schemas.BifrostListModelsResponse{Data: []schemas.Model{}})
	require.NoError(t, err)
	model, ok := converted.(gemini.GeminiModel)
	require.True(t, ok, "expected gemini.GeminiModel")
	assert.Equal(t, "models/gemini-3-pro-preview", model.Name)
}

// Both generation endpoints normalize the same native thinking config before
// governance can switch Gemini and Vertex. Exercise that conversion explicitly;
// native Vertex project/location URLs use the separate passthrough router.
func TestGenAIFlashLiteMinimalThinkingAfterRouting(t *testing.T) {
	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	for _, source := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
		for _, target := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
			for _, method := range []string{"generateContent", "streamGenerateContent"} {
				t.Run(string(source)+" to "+string(target)+"/"+method, func(t *testing.T) {
					body := []byte(`{"contents":[{"role":"user","parts":[{"text":"Say OK."}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"MINIMAL"}}}`)
					requestCtx := &fasthttp.RequestCtx{}
					requestCtx.SetUserValue("model", string(source)+"/gemini-3.1-flash-lite:"+method)
					requestCtx.Request.Header.SetMethod("POST")
					requestCtx.Request.SetBody(body)
					ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
					native := &gemini.GeminiGenerationRequest{}
					require.NoError(t, sonic.Unmarshal(body, native))
					require.NoError(t, route.PreCallback(requestCtx, ctx, native))
					assert.Equal(t, method == "streamGenerateContent", native.Stream)
					converted, err := route.RequestConverter(ctx, native)
					require.NoError(t, err)
					require.NotNil(t, converted.ResponsesRequest)
					normalized := converted.ResponsesRequest
					require.Equal(t, source, normalized.Provider)
					normalized.Provider = target
					// Inspect the normalized path even when explicit Gemini selection
					// also retained raw bytes; rerouting must not depend on that shortcut.
					out, err := gemini.ToGeminiResponsesRequest(ctx, normalized)
					require.NoError(t, err)
					require.NotNil(t, out.GenerationConfig.ThinkingConfig)
					require.NotNil(t, out.GenerationConfig.ThinkingConfig.ThinkingLevel)
					assert.Equal(t, "minimal", *out.GenerationConfig.ThinkingConfig.ThinkingLevel)
					assert.Nil(t, out.GenerationConfig.ThinkingConfig.ThinkingBudget)
				})
			}
		}
	}
}

// TestGenAISpeechReachesVertexGeminiTTS pins that a GenAI SDK speech request for a Gemini TTS model on Vertex keeps
// its voice through the route and comes back as inline audio.
func TestGenAISpeechReachesVertexGeminiTTS(t *testing.T) {
	rawBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"responseModalities":["AUDIO"],"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Kore"}}}}}`)
	requestCtx := &fasthttp.RequestCtx{}
	requestCtx.SetUserValue("model", "vertex/gemini-2.5-flash-tts:generateContent")
	requestCtx.Request.SetBody(rawBody)
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	geminiReq := &gemini.GeminiGenerationRequest{}
	require.NoError(t, sonic.Unmarshal(rawBody, geminiReq))
	require.NoError(t, extractAndSetModelAndRequestType(requestCtx, bifrostCtx, geminiReq))

	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	converted, err := route.RequestConverter(bifrostCtx, geminiReq)
	require.NoError(t, err)
	speech := converted.SpeechRequest
	require.NotNil(t, speech)
	assert.Equal(t, schemas.Vertex, speech.Provider)
	assert.Equal(t, "gemini-2.5-flash-tts", speech.Model)

	request, err := gemini.ToGeminiSpeechRequest(speech)
	require.NoError(t, err)
	assert.Equal(t, "Kore", request.GenerationConfig.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig.VoiceName)

	response, err := route.SpeechResponseConverter(bifrostCtx, &schemas.BifrostSpeechResponse{Audio: []byte("pcm-audio-bytes")})
	require.NoError(t, err)
	encoded, err := sonic.Marshal(response)
	require.NoError(t, err)
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("pcm-audio-bytes")), gjson.GetBytes(encoded, "candidates.0.content.parts.0.inlineData.data").String())
}

// TestGenAIStreamSpeechReachesVertexGeminiTTS pins that a streamGenerateContent speech request for a Gemini TTS
// model on Vertex is routed as a stream, and that the chunks the provider sends come back to the SDK as inline
// PCM audio, with the finish reason and token usage on the last one.
func TestGenAIStreamSpeechReachesVertexGeminiTTS(t *testing.T) {
	rawBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"responseModalities":["AUDIO"],"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Kore"}}}}}`)
	requestCtx := &fasthttp.RequestCtx{}
	requestCtx.SetUserValue("model", "vertex/gemini-2.5-flash-tts:streamGenerateContent")
	requestCtx.Request.SetBody(rawBody)
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	geminiReq := &gemini.GeminiGenerationRequest{}
	require.NoError(t, sonic.Unmarshal(rawBody, geminiReq))
	require.NoError(t, extractAndSetModelAndRequestType(requestCtx, bifrostCtx, geminiReq))
	assert.True(t, geminiReq.IsStreamingRequested(), "the :streamGenerateContent suffix makes it a stream")

	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	converted, err := route.RequestConverter(bifrostCtx, geminiReq)
	require.NoError(t, err)
	speech := converted.SpeechRequest
	require.NotNil(t, speech)
	assert.Equal(t, schemas.Vertex, speech.Provider)
	assert.Equal(t, "gemini-2.5-flash-tts", speech.Model)

	routing := schemas.BifrostResponseExtraFields{RoutingInfo: schemas.RoutingInfo{Provider: schemas.Vertex}}
	convert := route.StreamConfig.SpeechStreamResponseConverter
	_, delta, err := convert(bifrostCtx, &schemas.BifrostSpeechStreamResponse{Type: schemas.SpeechStreamResponseTypeDelta, Audio: []byte("pcm-chunk"), ExtraFields: routing})
	require.NoError(t, err)
	encoded, err := sonic.Marshal(delta)
	require.NoError(t, err)
	assert.Equal(t, "audio/L16;codec=pcm;rate=24000", gjson.GetBytes(encoded, "candidates.0.content.parts.0.inlineData.mimeType").String(), "the chunks are headerless PCM")
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("pcm-chunk")), gjson.GetBytes(encoded, "candidates.0.content.parts.0.inlineData.data").String())
	assert.False(t, gjson.GetBytes(encoded, "candidates.0.finishReason").Exists(), "a delta does not end the stream")

	usage := &schemas.SpeechUsage{InputTokens: 12, OutputTokens: 340, TotalTokens: 352}
	_, done, err := convert(bifrostCtx, &schemas.BifrostSpeechStreamResponse{Type: schemas.SpeechStreamResponseTypeDone, Usage: usage, ExtraFields: routing})
	require.NoError(t, err)
	encoded, err = sonic.Marshal(done)
	require.NoError(t, err)
	assert.Equal(t, "STOP", gjson.GetBytes(encoded, "candidates.0.finishReason").String())
	assert.Equal(t, int64(340), gjson.GetBytes(encoded, "usageMetadata.candidatesTokenCount").Int())
	assert.Equal(t, int64(352), gjson.GetBytes(encoded, "usageMetadata.totalTokenCount").Int())
}

// TestGenAIStreamSpeechForVertexChirpIsRefused pins that a streamGenerateContent request for Chirp 3 HD is routed
// as a stream and refused by the provider with a 400 the SDK can read. Cloud Text-to-Speech streams over gRPC
// only, so REST has nothing to send.
func TestGenAIStreamSpeechForVertexChirpIsRefused(t *testing.T) {
	rawBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"नमस्ते"}]}],"generationConfig":{"responseModalities":["AUDIO"],"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"hi-IN-Chirp3-HD-Erinome"}},"languageCode":"hi-IN"}}}`)
	requestCtx := &fasthttp.RequestCtx{}
	requestCtx.SetUserValue("model", "vertex/chirp-3-hd:streamGenerateContent")
	requestCtx.Request.SetBody(rawBody)
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	geminiReq := &gemini.GeminiGenerationRequest{}
	require.NoError(t, sonic.Unmarshal(rawBody, geminiReq))
	require.NoError(t, extractAndSetModelAndRequestType(requestCtx, bifrostCtx, geminiReq))
	assert.True(t, geminiReq.IsStreamingRequested(), "the :streamGenerateContent suffix makes it a stream")

	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	converted, err := route.RequestConverter(bifrostCtx, geminiReq)
	require.NoError(t, err)
	speech := converted.SpeechRequest
	require.NotNil(t, speech)
	assert.Equal(t, schemas.Vertex, speech.Provider)
	assert.Equal(t, "chirp-3-hd", speech.Model)

	provider, err := vertex.NewVertexProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}, nil)
	require.NoError(t, err)
	stream, bifrostErr := provider.SpeechStream(bifrostCtx, nil, func(context.Context) {}, schemas.Key{}, speech)
	require.Nil(t, stream)
	require.NotNil(t, bifrostErr)
	assert.Equal(t, fasthttp.StatusBadRequest, bifrostErr.EffectiveHTTPStatus())

	body, err := sonic.Marshal(route.ErrorConverter(bifrostCtx, bifrostErr))
	require.NoError(t, err)
	assert.Contains(t, gjson.GetBytes(body, "error.message").String(), "not supported")
}

// TestGenAIGenerateContentNullEntriesDoNotPanic pins that a JSON null inside a
// pointer slice of a generateContent body (parts, function declarations,
// function-response parts) is skipped by request-type detection and by every
// request converter: no panic, no error, the same request type the body would
// get without the null, and the valid entries beside it reach the Bifrost request.
func TestGenAIGenerateContentNullEntriesDoNotPanic(t *testing.T) {
	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	audio := `{"inlineData":{"mimeType":"audio/wav","data":"UklGRg=="}}`
	image := `{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgo="}}`
	cases := map[string]struct {
		model, body string
		wantType    schemas.RequestType
		wantContent string // text from a valid entry that must survive conversion; empty when the body has none
	}{
		"null part":                   {"gemini-2.5-flash:generateContent", `{"contents":[{"role":"user","parts":[null]}]}`, schemas.ResponsesRequest, ""},
		"null part before text":       {"gemini-2.5-flash:generateContent", `{"contents":[{"role":"user","parts":[null,{"text":"null-sibling-text"}]}]}`, schemas.ResponsesRequest, "null-sibling-text"},
		"null part stream":            {"gemini-2.5-flash:streamGenerateContent", `{"contents":[{"role":"user","parts":[null,{"text":"null-sibling-text"}]}]}`, schemas.ResponsesRequest, "null-sibling-text"},
		"null part count tokens":      {"gemini-2.5-flash:countTokens", `{"contents":[{"role":"user","parts":[null,{"text":"null-sibling-text"}]}]}`, schemas.CountTokensRequest, "null-sibling-text"},
		"null system part":            {"gemini-2.5-flash:generateContent", `{"systemInstruction":{"parts":[null,{"text":"null-sibling-system"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, schemas.ResponsesRequest, "null-sibling-system"},
		"null function declaration":   {"gemini-2.5-flash:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[null,{"name":"null_sibling_tool"}]}]}`, schemas.ResponsesRequest, "null_sibling_tool"},
		"null function response part": {"gemini-2.5-flash:generateContent", `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"null_sibling_fn","response":{},"parts":[null]}}]}]}`, schemas.ResponsesRequest, "null_sibling_fn"},
		"null part speech":            {"gemini-2.5-flash-preview-tts:generateContent", `{"contents":[{"role":"user","parts":[null,{"text":"null-sibling-text"}]}],"generationConfig":{"responseModalities":["AUDIO"]}}`, schemas.SpeechRequest, "null-sibling-text"},
		"null part transcription":     {"gemini-2.5-flash:generateContent", `{"contents":[{"role":"user","parts":[null,` + audio + `,{"text":"null-sibling-prompt"}]}]}`, schemas.TranscriptionRequest, "null-sibling-prompt"},
		"null part image generation":  {"gemini-2.5-flash-image:generateContent", `{"contents":[{"role":"user","parts":[null,{"text":"null-sibling-prompt"}]}],"generationConfig":{"responseModalities":["IMAGE"]}}`, schemas.ImageGenerationRequest, "null-sibling-prompt"},
		"null part image edit":        {"gemini-2.5-flash-image:generateContent", `{"contents":[{"role":"user","parts":[null,` + image + `,{"text":"null-sibling-prompt"}]}],"generationConfig":{"responseModalities":["IMAGE"]}}`, schemas.ImageEditRequest, "null-sibling-prompt"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rawBody := []byte(tc.body)
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue("model", tc.model)
			ctx.Request.Header.SetMethod("POST")
			ctx.Request.SetBody(rawBody)

			var detected schemas.RequestType
			require.NotPanics(t, func() { _, detected = extractModelAndRequestType(ctx) })
			assert.Equal(t, tc.wantType, detected, "request type detected for a body with a null entry")

			req := &gemini.GeminiGenerationRequest{}
			require.NoError(t, sonic.Unmarshal(rawBody, req))
			bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			var setupErr error
			require.NotPanics(t, func() { setupErr = extractAndSetModelAndRequestType(ctx, bifrostCtx, req) })
			require.NoError(t, setupErr)
			assert.Equal(t, strings.HasSuffix(tc.model, ":streamGenerateContent"), req.Stream, "stream flag")

			var bifrostReq *schemas.BifrostRequest
			var convErr error
			require.NotPanics(t, func() { bifrostReq, convErr = route.RequestConverter(bifrostCtx, req) })
			require.NoError(t, convErr)
			require.NotNil(t, bifrostReq)
			if tc.wantContent != "" {
				converted, err := sonic.Marshal(bifrostReq)
				require.NoError(t, err)
				assert.Contains(t, string(converted), tc.wantContent, "valid entry beside the null was dropped by conversion")
			}
		})
	}
}

// TestRewriteGeminiInteractionsRawRequestBody verifies an Interactions create is rewritten in the fields passthroughparse
// reads (system instruction, text parts of user and model steps, replayed function call arguments, function result
// values, a plain string input) and nowhere else. Synthetic payloads.
func TestRewriteGeminiInteractionsRawRequestBody(t *testing.T) {
	replacements := map[string]string{"alice@example.com": "[EMAIL]"}
	body := `{"model":"gemini-3.8-flash","system_instruction":"reply to alice@example.com","previous_interaction_id":"alice@example.com",` +
		`"input":[{"type":"user_input","content":[{"type":"text","text":"mail alice@example.com"},{"type":"image","uri":"alice@example.com"}]},` +
		`{"type":"model_output","content":[{"type":"text","text":"sent to alice@example.com"}]},` +
		`{"type":"function_result","name":"lookup","call_id":"c1","result":{"content":[{"type":"text","text":"found alice@example.com"}]}},` +
		`{"type":"thought","summary":[{"type":"text","text":"alice@example.com"}]},` +
		`{"type":"function_call","id":"alice@example.com","name":"send","arguments":{"to":"alice@example.com","cc":["alice@example.com"]}}]}`
	got, err := rewriteGeminiInteractionsRawRequestBody([]byte(body), replacements)
	require.NoError(t, err)
	assertRawPaths(t, got,
		[]string{"system_instruction", "input.0.content.0.text", "input.1.content.0.text", "input.2.result.content.0.text", "input.4.arguments.to", "input.4.arguments.cc.0"},
		map[string]string{"previous_interaction_id": "alice@example.com", "input.0.content.1.uri": "alice@example.com", "input.3.summary.0.text": "alice@example.com", "input.4.id": "alice@example.com"},
	)

	got, err = rewriteGeminiInteractionsRawRequestBody([]byte(`{"model":"gemini-3.8-flash","input":"mail alice@example.com"}`), replacements)
	require.NoError(t, err)
	assertRawPaths(t, got, []string{"input"}, nil)
}

// TestGenAIStreamFunctionCallArgumentsFollowsTheClient pins that /genai streams function call
// arguments as partialArgs only for a client that set streamFunctionCallArguments.
// TestGenAIStreamStateInManager pins that a generateContent stream keeps its state outside the
// request context, which holds an id only, and that the stream's cleanup drops it. Two streams with
// the same request id never share state.
func TestGenAIStreamStateInManager(t *testing.T) {
	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	require.NotNil(t, route.StreamConfig)
	entries := func() (n int) {
		genAIStreams.Range(func(_, _ any) bool { n++; return true })
		return n
	}
	start := entries()
	open := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, "same-id")
		_, _, err := route.StreamConfig.ResponsesStreamResponseConverter(ctx, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: new("hi")})
		require.NoError(t, err)
		return ctx
	}
	a, b := open(), open()
	assert.Nil(t, a.Value("gemini_stream_state"), "the state itself is not in the context")
	assert.Equal(t, start+2, entries())
	_, isString := a.Value(genAIStreamStateKey).(string)
	assert.True(t, isString, "the context holds a handle")
	assert.NotSame(t, genAIStreamState(a), genAIStreamState(b))
	require.NotNil(t, route.StreamConfig.Cleanup)
	route.StreamConfig.Cleanup(a)
	route.StreamConfig.Cleanup(a)
	route.StreamConfig.Cleanup(b)
	route.StreamConfig.Cleanup(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	assert.Equal(t, start, entries())
}

// BenchmarkGenAIStreamConverter converts one /genai stream of 20 text deltas, opening and
// releasing the stream's state, so the per-stream and per-chunk cost of that state shows.
func BenchmarkGenAIStreamConverter(b *testing.B) {
	var stream *StreamConfig
	for _, route := range CreateGenAIRouteConfigs("/genai") {
		if route.Path == "/genai/v1beta/models/{model:*}" && route.Method == "POST" {
			stream = route.StreamConfig
		}
	}
	if stream == nil {
		b.Fatal("no /genai stream route")
	}
	deltas := make([]*schemas.BifrostResponsesStreamResponse, 20)
	for i := range deltas {
		deltas[i] = &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: new("hello ")}
	}
	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		for _, delta := range deltas {
			if _, _, err := stream.ResponsesStreamResponseConverter(ctx, delta); err != nil {
				b.Fatal(err)
			}
		}
		if stream.Cleanup != nil {
			stream.Cleanup(ctx)
		}
	}
}

func TestGenAIStreamFunctionCallArgumentsFollowsTheClient(t *testing.T) {
	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")
	require.NotNil(t, route.StreamConfig)
	outputIndex := 0
	events := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: &outputIndex, Item: &schemas.ResponsesMessage{
			Type:                 new(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{Name: new("search"), CallID: new("call_1"), Arguments: new("")},
		}},
		{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, OutputIndex: &outputIndex, Delta: new(`{"q":"light`)},
		{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, OutputIndex: &outputIndex, Delta: new(`house"}`)},
		{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone, OutputIndex: &outputIndex, Arguments: new(`{"q":"lighthouse"}`)},
	}
	for _, tc := range []struct {
		name       string
		toolConfig string
		wantPieces bool
	}{
		{"client did not ask", ``, false},
		{"client said false", `,"toolConfig":{"functionCallingConfig":{"streamFunctionCallArguments":false}}`, false},
		{"client asked", `,"toolConfig":{"functionCallingConfig":{"streamFunctionCallArguments":true}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &gemini.GeminiGenerationRequest{}
			require.NoError(t, sonic.Unmarshal([]byte(`{"model":"vertex/gemini-3.8-flash","contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"search"}]}]`+tc.toolConfig+`}`), req))
			bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			t.Cleanup(func() { route.StreamConfig.Cleanup(bifrostCtx) })
			converted, err := route.RequestConverter(bifrostCtx, req)
			require.NoError(t, err)
			require.NotNil(t, converted.ResponsesRequest)
			var wire strings.Builder
			for _, ev := range events {
				_, chunk, err := route.StreamConfig.ResponsesStreamResponseConverter(bifrostCtx, ev)
				require.NoError(t, err)
				if chunk != nil {
					body, err := sonic.Marshal(chunk)
					require.NoError(t, err)
					wire.Write(body)
				}
			}
			if tc.wantPieces {
				assert.Contains(t, wire.String(), `"partialArgs"`)
				assert.Contains(t, wire.String(), `"functionCall":{}`)
				assert.NotContains(t, wire.String(), `"args"`)
			} else {
				assert.NotContains(t, wire.String(), "partialArgs")
				assert.NotContains(t, wire.String(), "willContinue")
				assert.Contains(t, wire.String(), `"args":{"q":"lighthouse"}`)
			}
		})
	}
}

func TestGenAIRouteAcceptsFloatTopK(t *testing.T) {
	route := findGenAIRouteForTest(t, CreateGenAIRouteConfigs("/genai"), "/genai/v1beta/models/{model:*}", "POST")

	cases := []struct {
		name   string
		model  string
		body   string
		wantOK bool
	}{
		{
			name:   "vertex generateContent float topK",
			model:  "vertex/gemini-2.5-flash:generateContent",
			body:   `{"contents":[{"role":"user","parts":[{"text":"Say hi"}]}],"generationConfig":{"topK":10.0}}`,
			wantOK: true,
		},
		{
			name:   "vertex streamGenerateContent float topK",
			model:  "vertex/gemini-2.5-flash:streamGenerateContent",
			body:   `{"contents":[{"role":"user","parts":[{"text":"Say hi"}]}],"generationConfig":{"topK":10.0}}`,
			wantOK: true,
		},
		{
			name:   "gemini generateContent snake_case float top_k",
			model:  "gemini/gemini-2.5-flash:generateContent",
			body:   `{"contents":[{"role":"user","parts":[{"text":"Say hi"}]}],"generation_config":{"top_k":10.0}}`,
			wantOK: true,
		},
		{
			name:   "fractional float topK rejected",
			model:  "vertex/gemini-2.5-flash:generateContent",
			body:   `{"contents":[{"role":"user","parts":[{"text":"Say hi"}]}],"generationConfig":{"topK":10.5}}`,
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requestCtx := &fasthttp.RequestCtx{}
			requestCtx.SetUserValue("model", tc.model)
			requestCtx.Request.Header.SetMethod("POST")
			requestCtx.Request.SetBody([]byte(tc.body))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

			req := route.GetRequestTypeInstance(ctx)
			err := parseJSONRequestBody([]byte(tc.body), req)
			if !tc.wantOK {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NoError(t, route.PreCallback(requestCtx, ctx, req))

			converted, err := route.RequestConverter(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, converted.ResponsesRequest)
			require.NotNil(t, converted.ResponsesRequest.Params)
			assert.Equal(t, 10, converted.ResponsesRequest.Params.ExtraParams["top_k"])

			out, err := gemini.ToGeminiResponsesRequest(ctx, converted.ResponsesRequest)
			require.NoError(t, err)
			require.NotNil(t, out.GenerationConfig.TopK)
			assert.Equal(t, 10, *out.GenerationConfig.TopK)
		})
	}
}
