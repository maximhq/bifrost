package gemini

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression tests for GenerationConfig dropping snake_case fields.
//
// Same bug class as the system_instruction drop fixed in systeminstructionalias_test.go: the
// Gemini REST surface is protobuf-derived, and protobuf JSON accepts BOTH the lowerCamelCase
// name and the original snake_case field name. Google's own SDKs emit snake_case. GenerationConfig
// tagged only camelCase and had no UnmarshalJSON, so every snake_case field was silently dropped -
// the request still returned 200, it just ignored the config entirely.
//
// The harness caught it as "content was not JSON" on 47.4.F /genai :generateContent across SEVEN
// providers (openai, azure, anthropic, bedrock, xai, deepseek, vertex). Every one returned 200 with
// markdown-fenced JSON, because response_mime_type/response_schema never bound and the model was
// merely asked in prose. Vertex went further and answered {"Greeting": {"text": "hi"}} - the wrong
// shape entirely, proving no schema was in force.

const greetingSchemaJSON = `{
	"type": "object",
	"properties": {"text": {"type": "string"}},
	"required": ["text"]
}`

// TestGenerationConfig_AcceptsSnakeCaseStructuredOutput is the cell 47.4.F sends verbatim.
func TestGenerationConfig_AcceptsSnakeCaseStructuredOutput(t *testing.T) {
	body := `{
		"response_mime_type": "application/json",
		"response_schema": ` + greetingSchemaJSON + `
	}`

	var cfg GenerationConfig
	require.NoError(t, json.Unmarshal([]byte(body), &cfg))

	assert.Equal(t, "application/json", cfg.ResponseMIMEType,
		"response_mime_type must not be dropped; without it the model is only asked in prose and replies with fenced JSON")
	require.NotNil(t, cfg.ResponseSchema, "response_schema must not be dropped")
	assert.Contains(t, cfg.ResponseSchema.Properties, "text")
}

// TestGenerationConfig_AcceptsCamelCaseStructuredOutput is the control: the spelling that
// already worked must keep working.
func TestGenerationConfig_AcceptsCamelCaseStructuredOutput(t *testing.T) {
	body := `{
		"responseMimeType": "application/json",
		"responseSchema": ` + greetingSchemaJSON + `
	}`

	var cfg GenerationConfig
	require.NoError(t, json.Unmarshal([]byte(body), &cfg))

	assert.Equal(t, "application/json", cfg.ResponseMIMEType)
	require.NotNil(t, cfg.ResponseSchema)
}

// TestGenerationConfig_CamelCaseWinsOverSnakeCase pins precedence, matching how every other
// alias in this package resolves a conflict: snake_case fills in only when camelCase is absent.
func TestGenerationConfig_CamelCaseWinsOverSnakeCase(t *testing.T) {
	body := `{
		"responseMimeType": "application/json",
		"response_mime_type": "text/plain"
	}`

	var cfg GenerationConfig
	require.NoError(t, json.Unmarshal([]byte(body), &cfg))

	assert.Equal(t, "application/json", cfg.ResponseMIMEType,
		"camelCase must win when both spellings are present")
}

// TestGenerationConfig_AcceptsSnakeCaseCommonFields covers the rest of the config surface. These
// were not what the harness caught, but they are dropped by the exact same mechanism, and Google's
// SDKs emit all of them in snake_case - so fixing only the two observed fields would leave the
// same trap armed for the next caller.
func TestGenerationConfig_AcceptsSnakeCaseCommonFields(t *testing.T) {
	body := `{
		"max_output_tokens": 2048,
		"stop_sequences": ["END"],
		"top_p": 0.5,
		"top_k": 7,
		"candidate_count": 1,
		"presence_penalty": 0.25,
		"frequency_penalty": 0.75,
		"response_logprobs": true,
		"media_resolution": "MEDIA_RESOLUTION_LOW",
		"thinking_config": {"thinking_budget": 1024, "include_thoughts": true}
	}`

	var cfg GenerationConfig
	require.NoError(t, json.Unmarshal([]byte(body), &cfg))

	assert.Equal(t, int32(2048), cfg.MaxOutputTokens, "max_output_tokens dropped")
	assert.Equal(t, []string{"END"}, cfg.StopSequences, "stop_sequences dropped")
	require.NotNil(t, cfg.TopP, "top_p dropped")
	assert.InDelta(t, 0.5, *cfg.TopP, 1e-9)
	require.NotNil(t, cfg.TopK, "top_k dropped")
	assert.Equal(t, 7, *cfg.TopK)
	assert.Equal(t, int32(1), cfg.CandidateCount, "candidate_count dropped")
	require.NotNil(t, cfg.PresencePenalty, "presence_penalty dropped")
	require.NotNil(t, cfg.FrequencyPenalty, "frequency_penalty dropped")
	assert.True(t, cfg.ResponseLogprobs, "response_logprobs dropped")
	assert.Equal(t, "MEDIA_RESOLUTION_LOW", cfg.MediaResolution, "media_resolution dropped")
	require.NotNil(t, cfg.ThinkingConfig, "thinking_config dropped")
	require.NotNil(t, cfg.ThinkingConfig.ThinkingBudget)
	assert.Equal(t, int32(1024), *cfg.ThinkingConfig.ThinkingBudget)
	require.NotNil(t, cfg.ThinkingConfig.IncludeThoughts)
	assert.True(t, *cfg.ThinkingConfig.IncludeThoughts)
}

func TestThinkingConfig_IncludeThoughtsExplicitFalse(t *testing.T) {
	const model = "gemini-2.5-flash"

	cases := []struct {
		name           string
		body           string
		wantReasoning  bool
		wantSummary    string
		wantIncludeOut bool
	}{
		{
			name:          "no thinkingConfig",
			body:          `{}`,
			wantReasoning: false,
		},
		{
			name:           "level only keeps default true",
			body:           `{"thinkingConfig": {"thinkingLevel": "LOW"}}`,
			wantReasoning:  true,
			wantSummary:    "",
			wantIncludeOut: true,
		},
		{
			name:           "level with explicit includeThoughts false",
			body:           `{"thinkingConfig": {"thinkingLevel": "LOW", "includeThoughts": false}}`,
			wantReasoning:  true,
			wantSummary:    "none",
			wantIncludeOut: false,
		},
		{
			name:           "explicit includeThoughts false alone (snake_case)",
			body:           `{"thinking_config": {"include_thoughts": false}}`,
			wantReasoning:  true,
			wantSummary:    "none",
			wantIncludeOut: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg GenerationConfig
			require.NoError(t, json.Unmarshal([]byte(tc.body), &cfg))

			req := &GeminiGenerationRequest{
				Model:            model,
				GenerationConfig: cfg,
			}
			params := req.convertGenerationConfigToResponsesParameters(schemas.Vertex, model)
			if !tc.wantReasoning {
				assert.Nil(t, params.Reasoning)
				return
			}
			require.NotNil(t, params.Reasoning)
			if tc.wantSummary == "" {
				assert.Nil(t, params.Reasoning.Summary)
			} else {
				require.NotNil(t, params.Reasoning.Summary)
				assert.Equal(t, tc.wantSummary, *params.Reasoning.Summary)
			}

			outCfg, err := req.convertParamsToGenerationConfigResponses(params, schemas.Vertex, model)
			require.NoError(t, err)
			require.NotNil(t, outCfg.ThinkingConfig)
			require.NotNil(t, outCfg.ThinkingConfig.IncludeThoughts)
			assert.Equal(t, tc.wantIncludeOut, *outCfg.ThinkingConfig.IncludeThoughts)
			wireJSON, err := json.Marshal(outCfg)
			require.NoError(t, err)
			if tc.wantIncludeOut {
				assert.Contains(t, string(wireJSON), `"includeThoughts":true`)
			} else {
				assert.Contains(t, string(wireJSON), `"includeThoughts":false`)
			}
		})
	}
}

func TestToGeminiChatCompletionRequest_ReasoningSummaryNone(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "gemini-2.5-flash"

	outNone, err := ToGeminiChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Vertex,
		Model:    model,
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What is 17 * 23?")},
			},
		},
		Params: &schemas.ChatParameters{
			Reasoning: &schemas.ChatReasoning{
				Effort:  schemas.Ptr("low"),
				Summary: schemas.Ptr("none"),
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, outNone.GenerationConfig.ThinkingConfig)
	require.NotNil(t, outNone.GenerationConfig.ThinkingConfig.IncludeThoughts)
	assert.False(t, *outNone.GenerationConfig.ThinkingConfig.IncludeThoughts)
	noneWire, err := json.Marshal(outNone)
	require.NoError(t, err)
	assert.Contains(t, string(noneWire), `"includeThoughts":false`)

	outDefault, err := ToGeminiChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Vertex,
		Model:    model,
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What is 17 * 23?")},
			},
		},
		Params: &schemas.ChatParameters{
			Reasoning: &schemas.ChatReasoning{
				Effort: schemas.Ptr("low"),
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, outDefault.GenerationConfig.ThinkingConfig)
	require.NotNil(t, outDefault.GenerationConfig.ThinkingConfig.IncludeThoughts)
	assert.True(t, *outDefault.GenerationConfig.ThinkingConfig.IncludeThoughts)
	defaultWire, err := json.Marshal(outDefault)
	require.NoError(t, err)
	assert.Contains(t, string(defaultWire), `"includeThoughts":true`)
}

func TestGenerationConfig_TopKAcceptsIntegerValuedFloat(t *testing.T) {
	unmarshalers := []struct {
		name string
		fn   func([]byte, any) error
	}{
		{"sonic", sonic.Unmarshal},
		{"encoding/json", json.Unmarshal},
	}

	validCases := []struct {
		name string
		body string
		want *int
	}{
		{"integer camelCase", `{"topK": 10}`, schemas.Ptr(10)},
		{"integer-valued float camelCase", `{"topK": 10.0}`, schemas.Ptr(10)},
		{"trailing zeros float camelCase", `{"topK": 10.000}`, schemas.Ptr(10)},
		{"zero float", `{"topK": 0.0}`, schemas.Ptr(0)},
		{"negative zero float", `{"topK": -0.0}`, schemas.Ptr(0)},
		{"negative integer float", `{"topK": -10.0}`, schemas.Ptr(-10)},
		{"scientific integer", `{"topK": 1e1}`, schemas.Ptr(10)},
		{"scientific explicit plus", `{"topK": 1e+1}`, schemas.Ptr(10)},
		{"scientific fractional mantissa integer value", `{"topK": 1.5e1}`, schemas.Ptr(15)},
		{"scientific small mantissa integer value", `{"topK": 0.001e3}`, schemas.Ptr(1)},
		{"scientific negative exponent integer value", `{"topK": 100.0e-1}`, schemas.Ptr(10)},
		{"zero with huge exponent", `{"topK": 0e99999999999999999999}`, schemas.Ptr(0)},
		{"int max float", `{"topK": ` + strconv.Itoa(math.MaxInt) + `.0}`, schemas.Ptr(math.MaxInt)},
		{"int min float", `{"topK": ` + strconv.Itoa(math.MinInt) + `.0}`, schemas.Ptr(math.MinInt)},
		{"integer-valued float snake_case", `{"top_k": 10.0}`, schemas.Ptr(10)},
		{"camelCase float beats snake_case", `{"topK": 10.0, "top_k": 20.0}`, schemas.Ptr(10)},
		{"explicit zero float camelCase beats snake_case", `{"topK": 0.0, "top_k": 20.0}`, schemas.Ptr(0)},
		{"explicit null camelCase beats snake_case", `{"topK": null, "top_k": 20.0}`, nil},
		{"explicit null camelCase", `{"topK": null}`, nil},
		{"explicit null snake_case", `{"top_k": null}`, nil},
	}

	for _, u := range unmarshalers {
		t.Run(u.name+"/valid", func(t *testing.T) {
			for _, tc := range validCases {
				t.Run(tc.name, func(t *testing.T) {
					var cfg GenerationConfig
					require.NoError(t, u.fn([]byte(tc.body), &cfg))
					if tc.want == nil {
						assert.Nil(t, cfg.TopK)
					} else {
						require.NotNil(t, cfg.TopK)
						assert.Equal(t, *tc.want, *cfg.TopK)
					}
				})
			}
		})

		t.Run(u.name+"/null clears prior value on reuse", func(t *testing.T) {
			for _, body := range []string{
				`{"topK": null}`,
				`{"TopK": null}`,
				`{"TOPK": null}`,
				`{"top_k": null}`,
				`{"Top_K": null}`,
				`{"TopK": null, "top_k": 20.0}`,
			} {
				cfg := GenerationConfig{TopK: schemas.Ptr(40)}
				require.NoError(t, u.fn([]byte(body), &cfg))
				assert.Nil(t, cfg.TopK, "body=%s", body)
			}

			// Control: omitting topK/top_k must leave a reused config's TopK intact.
			cfg := GenerationConfig{TopK: schemas.Ptr(40)}
			require.NoError(t, u.fn([]byte(`{"temperature": 0.5}`), &cfg))
			require.NotNil(t, cfg.TopK)
			assert.Equal(t, 40, *cfg.TopK)
		})

		invalidCases := []struct {
			name string
			body string
		}{
			{"fractional float camelCase", `{"topK": 10.5}`},
			{"fractional float snake_case", `{"top_k": 10.5}`},
			{"scientific fractional", `{"topK": 1e-1}`},
			{"scientific small mantissa fractional", `{"topK": 0.001e2}`},
			{"scientific negative exponent fractional", `{"topK": 100.0e-3}`},
			{"above float64 exact precision fractional", `{"topK": 9007199254740993.5}`},
			{"int64 max plus one float", `{"topK": 9223372036854775808.0}`},
			{"int64 min minus one float", `{"topK": -9223372036854775809.0}`},
			{"max int64 exponent", `{"topK": 1e+9223372036854775807}`},
			{"min int64 exponent", `{"topK": 1e-9223372036854775808}`},
			{"huge positive exponent", `{"topK": 1e99999999999999999999}`},
			{"huge negative exponent", `{"topK": 1e-99999999999999999999}`},
			{"quoted string", `{"topK": "10"}`},
			{"boolean", `{"topK": true}`},
			{"object", `{"topK": {}}`},
			{"array", `{"topK": []}`},
		}

		t.Run(u.name+"/invalid", func(t *testing.T) {
			for _, tc := range invalidCases {
				t.Run(tc.name, func(t *testing.T) {
					var cfg GenerationConfig
					require.Error(t, u.fn([]byte(tc.body), &cfg))
				})
			}
		})
	}
}

func TestGeminiGenerationRequest_FloatTopKRoundTripsAsInt(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	const model = "gemini-2.5-flash"

	bodies := []struct {
		name string
		body string
	}{
		{
			name: "camelCase float topK (google-genai SDK wire format)",
			body: `{"contents":[{"role":"user","parts":[{"text":"Say hi"}]}],"generationConfig":{"topK":10.0}}`,
		},
		{
			name: "snake_case float top_k",
			body: `{"contents":[{"role":"user","parts":[{"text":"Say hi"}]}],"generation_config":{"top_k":10.0}}`,
		},
	}

	for _, tc := range bodies {
		t.Run(tc.name, func(t *testing.T) {
			var req GeminiGenerationRequest
			require.NoError(t, sonic.Unmarshal([]byte(tc.body), &req))
			req.Model = "vertex/" + model
			require.NotNil(t, req.GenerationConfig.TopK)
			assert.Equal(t, 10, *req.GenerationConfig.TopK)

			bifrostReq := req.ToBifrostResponsesRequest(ctx)
			require.NotNil(t, bifrostReq)
			require.NotNil(t, bifrostReq.Params)
			assert.Equal(t, 10, bifrostReq.Params.ExtraParams["top_k"])

			outReq, err := ToGeminiResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			require.NotNil(t, outReq.GenerationConfig.TopK)
			assert.Equal(t, 10, *outReq.GenerationConfig.TopK)

			wireJSON, err := json.Marshal(outReq)
			require.NoError(t, err)
			assert.Contains(t, string(wireJSON), `"topK":10`)
			assert.NotContains(t, string(wireJSON), `"topK":10.0`)
		})
	}

	t.Run("countTokens envelope with float topK", func(t *testing.T) {
		var req GeminiCountTokensRequest
		err := sonic.Unmarshal([]byte(`{"generateContentRequest":{"contents":[{"role":"user","parts":[{"text":"Say hi"}]}],"generationConfig":{"topK":10.0}}}`), &req)
		require.NoError(t, err)
		require.NotNil(t, req.GenerateContentRequest)
		require.NotNil(t, req.GenerateContentRequest.GenerationConfig.TopK)
		assert.Equal(t, 10, *req.GenerateContentRequest.GenerationConfig.TopK)
	})

	t.Run("batch inline request with float topK", func(t *testing.T) {
		req, err := ToGeminiBatchGenerateContentRequest(map[string]interface{}{
			"contents": []interface{}{
				map[string]interface{}{
					"role":  "user",
					"parts": []interface{}{map[string]interface{}{"text": "Say hi"}},
				},
			},
			"generationConfig": map[string]interface{}{
				"topK": 10.0,
			},
		})
		require.NoError(t, err)
		require.NotNil(t, req.GenerationConfig)
		require.NotNil(t, req.GenerationConfig.TopK)
		assert.Equal(t, 10, *req.GenerationConfig.TopK)
	})
}
