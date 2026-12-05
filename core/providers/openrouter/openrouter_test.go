package openrouter_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/openrouter"
	"github.com/tidwall/gjson"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestOpenRouter(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")) == "" {
		t.Skip("Skipping OpenRouter tests because OPENROUTER_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:             schemas.OpenRouter,
		ChatModel:            "openai/gpt-4.1",
		VisionModel:          "openai/gpt-4o",
		TextModel:            "google/gemini-2.5-flash",
		EmbeddingModel:       "qwen/qwen3-embedding-4b",
		ReasoningModel:       "openai/gpt-oss-120b",
		PromptCachingModel:   "anthropic/claude-sonnet-4.6", // Claude is the only OpenRouter model with explicit caching; its Responses half was broken until #6290
		TranscriptionModel:   "openai/gpt-4o-mini-transcribe",
		SpeechSynthesisModel: "minimax/speech-2.8-turbo",
		DecisionModel:        "typesafe/jev-1.13",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:             true,
			SimpleChat:                 true,
			CompletionStream:           true,
			MultiTurnConversation:      true,
			ToolCalls:                  true,
			ToolCallsStreaming:         false, // OpenRouter's responses API is in Beta
			MultipleToolCalls:          true,
			MultipleToolCallsStreaming: true,
			End2EndToolCalling:         true,
			AutomaticFunctionCall:      true,
			ImageURL:                   false, // OpenRouter's responses API is in Beta
			ImageBase64:                false, // OpenRouter's responses API is in Beta
			MultipleImages:             false, // OpenRouter's responses API is in Beta
			FileBase64:                 false, // Responses API times out (300s+) with file input
			FileURL:                    false, // Responses API times out (300s+) with file input
			CompleteEnd2End:            false, // OpenRouter's responses API is in Beta
			Reasoning:                  true,
			PromptCaching:              true, // Gates the three tool-block scenarios; two of them issue Responses requests, which is what #6290 broke
			ListModels:                 true,
			StructuredOutputs:          true, // Structured outputs with nullable enum support
			Embedding:                  true,
			SpeechSynthesis:            true,  // Supported via OpenAI-compatible /v1/audio/speech
			SpeechSynthesisStream:      false, // Streaming not offered by upstream OpenRouter API
			Transcription:              true,  // Supported via OpenAI-compatible /v1/audio/transcriptions
			TranscriptionStream:        false, // Streaming not offered by upstream OpenRouter API
			Decision:                   true,  // Native via /api/alpha/decisions for TypeSafe System One models
		},
	}

	t.Run("OpenRouterTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

func TestOpenRouterAnthropicMessagesContextManagement(t *testing.T) {
	for _, integration := range []string{"anthropic", "openai"} {
		t.Run(integration, func(t *testing.T) {
			wantPath := "/v1/responses"
			if integration == "anthropic" {
				wantPath = "/v1/messages"
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != wantPath {
					t.Errorf("request path = %q, want %q", r.URL.Path, wantPath)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if got := r.Header.Get("Authorization"); got != "Bearer openrouter-key" {
					t.Error("missing the selected provider key")
				}
				w.Header().Set("Content-Type", "application/json")
				if integration != "anthropic" {
					io.WriteString(w, `{"id":"resp_test","object":"response","model":"anthropic/claude-opus-5-5","output":[],"status":"completed"}`)
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read upstream body: %v", err)
				}
				for path, want := range map[string]string{
					"model":                           "anthropic/claude-opus-5-5",
					"provider.only.0":                 "anthropic",
					"provider.allow_fallbacks":        "false",
					"context_management.edits.0.type": "clear_thinking_20251015",
				} {
					if got := gjson.GetBytes(body, path); !got.Exists() || got.String() != want {
						t.Errorf("upstream %s = %q, want %q", path, got.String(), want)
					}
				}
				io.WriteString(w, `{"id":"gen_test","type":"message","model":"anthropic/claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ready"}],"stop_reason":"end_turn","usage":{"input_tokens":18,"output_tokens":5,"cost":0.000172}}`)
			}))
			defer upstream.Close()
			provider := openrouter.NewOpenRouterProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{BaseURL: upstream.URL, AllowPrivateNetwork: true},
			}, bifrost.NewDefaultLogger(schemas.LogLevelError))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyIntegrationType, integration)
			ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
			var messages anthropic.AnthropicMessageRequest
			if err := schemas.Unmarshal([]byte(`{"model":"openrouter/anthropic/claude-opus-5-5","max_tokens":32,"messages":[{"role":"user","content":"Reply ready."}],"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}}`), &messages); err != nil {
				t.Fatal(err)
			}
			messages.SetExtraParams(map[string]interface{}{"provider": map[string]interface{}{"only": []string{"anthropic"}, "allow_fallbacks": false}})
			resp, bifrostErr := provider.Responses(ctx, schemas.Key{Value: *schemas.NewSecretVar("openrouter-key")}, messages.ToBifrostResponsesRequest(ctx))
			if bifrostErr != nil {
				t.Fatalf("responses failed: %+v", bifrostErr)
			}
			if integration == "anthropic" && (resp.Usage == nil || resp.Usage.Cost == nil || resp.Usage.Cost.TotalCost != .000172) {
				t.Fatalf("response lost upstream cost: %+v", resp.Usage)
			}
		})
	}
}

// BenchmarkOpenRouterUsesNativeMessages measures the route check every OpenRouter Responses
// attempt now runs: once in core's attempt setup and once in the provider.
func BenchmarkOpenRouterUsesNativeMessages(b *testing.B) {
	request := &schemas.BifrostResponsesRequest{Model: "anthropic/claude-opus-5-5", Params: &schemas.ResponsesParameters{}}
	native := &schemas.BifrostResponsesRequest{Model: "anthropic/claude-opus-5-5", Params: &schemas.ResponsesParameters{
		ExtraParams: map[string]interface{}{"context_management": map[string]interface{}{}},
	}}
	for _, tc := range []struct {
		name        string
		integration string
		request     *schemas.BifrostResponsesRequest
	}{
		{"openai integration", "openai", request},
		{"anthropic integration without Messages parameters", "anthropic", request},
		{"anthropic integration with context edits", "anthropic", native},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyIntegrationType, tc.integration)
			b.ReportAllocs()
			for b.Loop() {
				openrouter.UsesNativeMessages(ctx, tc.request)
			}
		})
	}
}
