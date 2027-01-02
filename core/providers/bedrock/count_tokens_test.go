package bedrock

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/internal/memtest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// claudeCodeCountBody is a count body in the shape Claude Code sends through
// CountTokensCommand: an InvokeModel Messages body with a system prompt, a tool and
// adaptive thinking. AWS counts it as 605 tokens on anthropic.claude-sonnet-4-6.
const claudeCodeCountBody = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":1,"system":[{"type":"text","text":"You are Claude Code."}],"tools":[{"name":"Bash","description":"Run a shell command","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}],"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"Hello there, how are you doing today?"}]}`

// invokeModelCountEnvelope wraps an InvokeModel body in the CountTokens invokeModel input.
func invokeModelCountEnvelope(body string) []byte {
	return []byte(`{"input":{"invokeModel":{"body":"` + base64.StdEncoding.EncodeToString([]byte(body)) + `"}}}`)
}

func TestBedrockCountTokensRequestToBifrostResponsesRequest(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("invokeModel body converts as the InvokeModel route converts it", func(t *testing.T) {
		var countReq BedrockCountTokensRequest
		require.NoError(t, sonic.Unmarshal(invokeModelCountEnvelope(claudeCodeCountBody), &countReq))
		require.NotNil(t, countReq.Input.InvokeModel)
		assert.JSONEq(t, claudeCodeCountBody, string(countReq.Input.InvokeModel.Body), "the base64 body must decode to the client's JSON")
		countReq.ModelID = "bedrock/global.anthropic.claude-sonnet-4-6"

		got, err := countReq.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)

		var invokeReq BedrockInvokeRequest
		require.NoError(t, sonic.Unmarshal([]byte(claudeCodeCountBody), &invokeReq))
		invokeReq.ModelID = countReq.ModelID
		want, err := invokeReq.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		assert.Equal(t, want, got)

		assert.Equal(t, schemas.Bedrock, got.Provider)
		assert.Equal(t, "global.anthropic.claude-sonnet-4-6", got.Model)
		require.NotNil(t, got.Params)
		require.Len(t, got.Params.Tools, 1)
		assert.Equal(t, "Bash", *got.Params.Tools[0].Name)
		assert.NotNil(t, got.Params.Reasoning, "adaptive thinking must survive the conversion")
	})

	t.Run("converse input converts as before", func(t *testing.T) {
		var countReq BedrockCountTokensRequest
		require.NoError(t, sonic.Unmarshal([]byte(`{"input":{"converse":{"messages":[{"role":"user","content":[{"text":"Hello there"}]}]}}}`), &countReq))
		countReq.ModelID = "bedrock/global.anthropic.claude-sonnet-4-6"
		countReq.Input.Converse.ModelID = countReq.ModelID

		got, err := countReq.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		want, err := countReq.Input.Converse.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, "global.anthropic.claude-sonnet-4-6", got.Model)
	})

	for _, tc := range []struct {
		name     string
		envelope []byte
		wantErr  string
	}{
		{"neither input form", []byte(`{"input":{}}`), "input.converse or input.invokeModel is required"},
		{"invokeModel body is not JSON", invokeModelCountEnvelope("not json"), "input.invokeModel.body is not a JSON request body"},
		{"invokeModel body is not a Messages request", invokeModelCountEnvelope(`{"prompt":"\n\nHuman: hi\n\nAssistant:","max_tokens_to_sample":10}`), "input.invokeModel.body must be a Messages request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var countReq BedrockCountTokensRequest
			require.NoError(t, sonic.Unmarshal(tc.envelope, &countReq))
			countReq.ModelID = "bedrock/global.anthropic.claude-sonnet-4-6"
			_, err := countReq.ToBifrostResponsesRequest(ctx)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// AWS CountTokens refuses output_config.effort and a tool's eager_input_streaming
// ("Extra inputs are not permitted"), which Bifrost adds on the way to InvokeModel and
// Converse. Everything else in the body must survive.
func TestDropCountTokensRefusedFields(t *testing.T) {
	t.Run("InvokeModel body", func(t *testing.T) {
		body := []byte(`{"max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],` +
			`"tools":[{"name":"Bash","input_schema":{"type":"object","properties":{"command":{"type":"string"}}},"eager_input_streaming":true},` +
			`{"name":"Read","input_schema":{"type":"object"}},` +
			`{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"},` +
			`{"name":"Write","input_schema":{"type":"object"},"eager_input_streaming":false,"defer_loading":true}],` +
			`"thinking":{"type":"adaptive"},"output_config":{"effort":"high","format":{"type":"json_schema","schema":{"type":"object"}}},` +
			`"anthropic_version":"bedrock-2023-05-31","anthropic_beta":["fine-grained-tool-streaming-2025-05-14"]}`)
		got, err := dropCountTokensRefusedFields(body, "output_config")
		require.NoError(t, err)

		tools := gjson.GetBytes(got, "tools").Array()
		require.Len(t, tools, 4, "body=%s", got)
		for i, tool := range tools {
			assert.False(t, tool.Get("eager_input_streaming").Exists(), "tools.%d keeps eager_input_streaming: %s", i, got)
		}
		assert.Equal(t, "Bash", tools[0].Get("name").String())
		assert.Equal(t, "string", tools[0].Get("input_schema.properties.command.type").String())
		assert.Equal(t, "tool_search_tool_regex_20251119", tools[2].Get("type").String())
		assert.True(t, tools[3].Get("defer_loading").Bool())
		assert.False(t, gjson.GetBytes(got, "output_config.effort").Exists(), "body=%s", got)
		assert.Equal(t, "json_schema", gjson.GetBytes(got, "output_config.format.type").String(), "structured output is counted, so it stays")
		assert.Equal(t, "adaptive", gjson.GetBytes(got, "thinking.type").String())
		assert.Equal(t, "fine-grained-tool-streaming-2025-05-14", gjson.GetBytes(got, "anthropic_beta.0").String())
		assert.Equal(t, int64(1), gjson.GetBytes(got, "max_tokens").Int())
	})

	t.Run("Converse envelope", func(t *testing.T) {
		body := []byte(`{"input":{"converse":{"messages":[{"role":"user","content":[{"text":"hi"}]}],` +
			`"additionalModelRequestFields":{"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}}}}`)
		got, err := dropCountTokensRefusedFields(body, "input.converse.additionalModelRequestFields.output_config")
		require.NoError(t, err)
		assert.False(t, gjson.GetBytes(got, "input.converse.additionalModelRequestFields.output_config.effort").Exists(), "body=%s", got)
		assert.Equal(t, "adaptive", gjson.GetBytes(got, "input.converse.additionalModelRequestFields.thinking.type").String())
		assert.Equal(t, "hi", gjson.GetBytes(got, "input.converse.messages.0.content.0.text").String())
	})

	t.Run("nothing to drop returns the body unchanged", func(t *testing.T) {
		body := []byte(`{"max_tokens":1,"tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`)
		got, err := dropCountTokensRefusedFields(body, "output_config")
		require.NoError(t, err)
		assert.Equal(t, string(body), string(got))
	})

	// Bifrost adds eager_input_streaming only on some Bedrock models (not Haiku or Opus 4.6),
	// so a count body often has tools and nothing to drop. Reading tools copies the array
	// once; a second copy is a rewrite buffer built and thrown away.
	t.Run("nothing to drop does not copy the tools", func(t *testing.T) {
		tools := make([]string, 20)
		for i := range tools {
			tools[i] = `{"name":"Tool` + strings.Repeat("x", i) + `","description":"` + strings.Repeat("Runs a command. ", 40) + `","input_schema":{"type":"object"}}`
		}
		body := []byte(`{"max_tokens":1,"tools":[` + strings.Join(tools, ",") + `],"messages":[{"role":"user","content":"hi"}]}`)
		toolsBytes := int64(len(gjson.GetBytes(body, "tools").Raw))

		allocated := memtest.AllocBytesPerOp(func() {
			if _, err := dropCountTokensRefusedFields(body, "output_config"); err != nil {
				t.Fatal(err)
			}
		})
		assert.Less(t, allocated, toolsBytes*3/2, "allocated %d bytes for a %d-byte tools array", allocated, toolsBytes)
	})
}

// newCountTokensTestProvider builds a Bedrock provider whose bedrock-runtime host is a
// local TLS server answering every request with status and response. It returns the
// path and body of the last request the server received.
func newCountTokensTestProvider(t *testing.T, status int, response string) (*BedrockProvider, func() (string, []byte)) {
	t.Helper()
	var mu sync.Mutex
	var path string
	var body []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, _ := io.ReadAll(r.Body)
		mu.Lock()
		path, body = r.URL.EscapedPath(), received
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(srv.Close)

	provider, err := NewBedrockProvider(&schemas.ProviderConfig{
		NetworkConfig:            schemas.NetworkConfig{BaseURL: srv.URL + "/", DefaultRequestTimeoutInSeconds: 10, InsecureSkipVerify: true},
		ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 1},
	}, noopLogger{})
	require.NoError(t, err)
	return provider, func() (string, []byte) {
		mu.Lock()
		defer mu.Unlock()
		return path, body
	}
}

// Claude Code counts with an InvokeModel body against a cross-region profile id. AWS
// counts only foundation-model ids, and refuses output_config.effort and
// eager_input_streaming, which Bifrost's InvokeModel egress adds for adaptive thinking
// and tools. All three made the count fail or fall back to an estimate.
func TestBedrockCountTokensClaudeCodeBody(t *testing.T) {
	key := schemas.Key{Value: *schemas.NewSecretVar("test-bearer-token"), BedrockKeyConfig: &schemas.BedrockKeyConfig{Region: secret("us-east-1")}}
	// claudeCodeRequest converts claudeCodeCountBody as the /bedrock count-tokens route does.
	claudeCodeRequest := func(t *testing.T, model string) (*schemas.BifrostContext, *schemas.BifrostResponsesRequest) {
		t.Helper()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		var invokeReq BedrockInvokeRequest
		require.NoError(t, sonic.Unmarshal([]byte(claudeCodeCountBody), &invokeReq))
		invokeReq.ModelID = "bedrock/" + model
		req, err := invokeReq.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		ctx.SetValue(BedrockContextKeyAnthropicInvokeIngress, true)
		return ctx, req
	}
	decodedInvokeBody := func(t *testing.T, envelope []byte) []byte {
		t.Helper()
		encoded := gjson.GetBytes(envelope, "input.invokeModel.body")
		require.True(t, encoded.Exists(), "expected the invokeModel input form, got %s", envelope)
		decoded, err := base64.StdEncoding.DecodeString(encoded.String())
		require.NoError(t, err)
		return decoded
	}

	t.Run("counted on the foundation model without the refused fields", func(t *testing.T) {
		provider, received := newCountTokensTestProvider(t, http.StatusOK, `{"inputTokens":605}`)
		ctx, req := claudeCodeRequest(t, "global.anthropic.claude-sonnet-4-6")

		resp, bifrostErr := provider.CountTokens(ctx, key, req)
		require.Nil(t, bifrostErr)
		assert.Equal(t, 605, resp.InputTokens)

		path, envelope := received()
		assert.Equal(t, "/model/anthropic.claude-sonnet-4-6/count-tokens", path)
		body := decodedInvokeBody(t, envelope)
		assert.False(t, gjson.GetBytes(body, "tools.0.eager_input_streaming").Exists(), "body=%s", body)
		assert.False(t, gjson.GetBytes(body, "output_config.effort").Exists(), "body=%s", body)
		assert.Equal(t, "adaptive", gjson.GetBytes(body, "thinking.type").String(), "body=%s", body)
		assert.Equal(t, "Bash", gjson.GetBytes(body, "tools.0.name").String())
		assert.Equal(t, "command", gjson.GetBytes(body, "tools.0.input_schema.required.0").String())
		assert.Equal(t, "You are Claude Code.", gjson.GetBytes(body, "system.0.text").String())
		assert.True(t, gjson.GetBytes(body, "max_tokens").Exists(), "AWS requires max_tokens on a count body: %s", body)
	})

	t.Run("a model AWS cannot count gets an estimate over the decoded body", func(t *testing.T) {
		provider, received := newCountTokensTestProvider(t, http.StatusBadRequest, `{"message":"The provided model doesn't support counting tokens."}`)
		ctx, req := claudeCodeRequest(t, "global.anthropic.claude-sonnet-5-5")

		resp, bifrostErr := provider.CountTokens(ctx, key, req)
		require.Nil(t, bifrostErr)

		path, envelope := received()
		assert.Equal(t, "/model/anthropic.claude-sonnet-5-5/count-tokens", path)
		body := decodedInvokeBody(t, envelope)
		assert.InDelta(t, (len(body)+estimatedBytesPerToken-1)/estimatedBytesPerToken, resp.InputTokens, 1, "the estimate measures the decoded body")
		assert.Less(t, resp.InputTokens, (len(envelope)+estimatedBytesPerToken-1)/estimatedBytesPerToken, "base64 must not inflate the estimate")
	})

	t.Run("converse count with reasoning drops output_config.effort", func(t *testing.T) {
		provider, received := newCountTokensTestProvider(t, http.StatusOK, `{"inputTokens":44}`)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		role := schemas.ResponsesInputMessageRoleUser
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-sonnet-4-6",
			Input:    []schemas.ResponsesMessage{{Role: &role, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello there")}}},
			Params:   &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")}},
		}

		resp, bifrostErr := provider.CountTokens(ctx, key, req)
		require.Nil(t, bifrostErr)
		assert.Equal(t, 44, resp.InputTokens)

		path, envelope := received()
		assert.Equal(t, "/model/anthropic.claude-sonnet-4-6/count-tokens", path)
		fields := gjson.GetBytes(envelope, "input.converse.additionalModelRequestFields")
		require.True(t, fields.Exists(), "expected additionalModelRequestFields on the converse input: %s", envelope)
		assert.False(t, fields.Get("output_config.effort").Exists(), "envelope=%s", envelope)
		assert.True(t, fields.Get("thinking").Exists(), "thinking is counted, so it stays: %s", envelope)
	})

	for _, tc := range []struct {
		name     string
		model    string
		arn      string
		wantPath string
	}{
		{name: "a region-prefixed profile id", model: "us-west-2/global.anthropic.claude-sonnet-4-6", wantPath: "/model/anthropic.claude-sonnet-4-6/count-tokens"},
		{name: "a foundation id", model: "anthropic.claude-sonnet-4-6", wantPath: "/model/anthropic.claude-sonnet-4-6/count-tokens"},
		{
			name:     "an ARN keeps its own path",
			model:    "global.anthropic.claude-sonnet-4-6",
			arn:      "arn:aws:bedrock:us-east-1:123456789012:inference-profile",
			wantPath: "/model/" + url.PathEscape("arn:aws:bedrock:us-east-1:123456789012:inference-profile/global.anthropic.claude-sonnet-4-6") + "/count-tokens",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, received := newCountTokensTestProvider(t, http.StatusOK, `{"inputTokens":26}`)
			ctx, req := claudeCodeRequest(t, tc.model)
			k := key
			if tc.arn != "" {
				k.BedrockKeyConfig = &schemas.BedrockKeyConfig{Region: secret("us-east-1"), ARN: secret(tc.arn)}
			}
			_, bifrostErr := provider.CountTokens(ctx, k, req)
			require.Nil(t, bifrostErr)
			path, _ := received()
			assert.Equal(t, tc.wantPath, path)
		})
	}
}

func TestIsCountTokensUnsupported(t *testing.T) {
	tests := []struct {
		name     string
		err      *schemas.BifrostError
		expected bool
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
		{
			name:     "nil error field",
			err:      &schemas.BifrostError{},
			expected: false,
		},
		{
			name: "matching bedrock error message",
			err: &schemas.BifrostError{
				Error: &schemas.ErrorField{
					Message: "The provided model doesn't support counting tokens.",
				},
			},
			expected: true,
		},
		{
			name: "matching message with different casing",
			err: &schemas.BifrostError{
				Error: &schemas.ErrorField{
					Message: "the provided model DOESN'T SUPPORT COUNTING TOKENS.",
				},
			},
			expected: true,
		},
		{
			name: "unrelated error message",
			err: &schemas.BifrostError{
				Error: &schemas.ErrorField{
					Message: "access denied",
				},
			},
			expected: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, isCountTokensUnsupported(tc.err))
		})
	}
}

func TestEstimateTokenCount(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		expected int
	}{
		{
			name:     "empty input",
			input:    []byte{},
			expected: 0,
		},
		{
			name:     "nil input",
			input:    nil,
			expected: 0,
		},
		{
			name:     "exact multiple of 4",
			input:    make([]byte, 100),
			expected: 25,
		},
		{
			name:     "rounds up",
			input:    make([]byte, 101),
			expected: 26,
		},
		{
			name:     "single byte",
			input:    []byte("x"),
			expected: 1,
		},
		{
			name:     "realistic json body",
			input:    []byte(`{"messages":[{"role":"user","content":"Hello, how are you today?"}],"model":"us.anthropic.claude-sonnet-4-6"}`),
			expected: 28,
		},
		{
			// 120 bytes encode to 160 base64 characters; the estimate counts the 120.
			name:     "invokeModel body is measured decoded",
			input:    invokeModelCountEnvelope(strings.Repeat("a", 120)),
			expected: 30,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, estimateTokenCount(tc.input))
		})
	}
}

// BenchmarkBedrockBuildCountTokensBody builds the count body for a Claude Code request
// with 20 tools and adaptive thinking, the InvokeModel form that drops refused fields. On
// Sonnet 4.6 Bifrost adds eager_input_streaming to every tool, so each one is rewritten; on
// Opus 4.6 it adds none, so there is nothing to drop.
func BenchmarkBedrockBuildCountTokensBody(b *testing.B) {
	tools := make([]string, 20)
	for i := range tools {
		tools[i] = `{"name":"Tool` + strings.Repeat("x", i) + `","description":"` + strings.Repeat("Runs a command. ", 40) + `","input_schema":{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"number"}},"required":["command"]}}`
	}
	body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":1,"system":[{"type":"text","text":"` + strings.Repeat("You are Claude Code. ", 400) + `"}],` +
		`"tools":[` + strings.Join(tools, ",") + `],"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"Hello there, how are you doing today?"}]}`
	provider := &BedrockProvider{}
	for _, tc := range []struct{ name, model string }{
		{"sonnet_4_6_drops_eager_input_streaming", "global.anthropic.claude-sonnet-4-6"},
		{"opus_4_6_nothing_to_drop", "global.anthropic.claude-opus-4-6-v1"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			var invokeReq BedrockInvokeRequest
			require.NoError(b, sonic.Unmarshal([]byte(body), &invokeReq))
			invokeReq.ModelID = "bedrock/" + tc.model
			req, err := invokeReq.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(b, err)
			ctx.SetValue(BedrockContextKeyAnthropicInvokeIngress, true)

			b.ReportAllocs()
			for b.Loop() {
				if _, err := provider.buildCountTokensBody(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
