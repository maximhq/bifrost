package alchemy

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/providers/openai"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

// These benchmarks sit in package alchemy because the Responses validator and the model-limit
// step are unexported. Run with:
//
//	go test ./providers/alchemy/ -run '^$' -bench . -benchmem

// BenchmarkAlchemyToOpenAIChatRequest measures the chat conversion with Alchemy's compatibility
// rewrite, against the same request for another OpenAI-compatible provider.
func BenchmarkAlchemyToOpenAIChatRequest(b *testing.B) {
	for _, provider := range []schemas.ModelProvider{schemas.Nebius, schemas.Alchemy} {
		b.Run(string(provider), func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			tier := schemas.BifrostServiceTier("priority")
			metadata := map[string]any{"trace": "bench"}
			req := &schemas.BifrostChatRequest{
				Provider: provider,
				Model:    "zai-org/GLM-5.3",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: schemas.Ptr(256),
					PromptCacheKey:      schemas.Ptr("session-1"),
					ServiceTier:         &tier,
					Store:               schemas.Ptr(true),
					Metadata:            &metadata,
					Verbosity:           schemas.Ptr("low"),
					Reasoning:           &schemas.ChatReasoning{Effort: schemas.Ptr("max")},
					ExtraParams:         map[string]interface{}{"max_tokens": 256, "chat_template_kwargs": map[string]any{"enable_thinking": true}},
				},
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = openai.ToOpenAIChatRequest(ctx, req)
			}
		})
	}
}

// BenchmarkValidateResponsesRequest measures the stateless and function-tools checks every
// Alchemy Responses request goes through, with tools both in params and in extra params.
func BenchmarkValidateResponsesRequest(b *testing.B) {
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Alchemy,
		Model:    "zai-org/GLM-5.3",
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather")}},
		},
	}
	withExtraTools := &schemas.BifrostResponsesRequest{
		Provider: schemas.Alchemy,
		Model:    "zai-org/GLM-5.3",
		Params: &schemas.ResponsesParameters{ExtraParams: map[string]interface{}{
			"tools": []any{map[string]any{"type": "function", "name": "get_time", "parameters": map[string]any{"type": "object"}}},
		}},
	}
	for name, r := range map[string]*schemas.BifrostResponsesRequest{"params_tools": req, "extra_params_tools": withExtraTools} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := validateResponsesRequest(r); err != nil {
					b.Fatal(err.Error.Message)
				}
			}
		})
	}
}

// BenchmarkApplyListedModelLimits measures reading max_context and max_output from a
// three-model /v1/models body onto the converted models.
func BenchmarkApplyListedModelLimits(b *testing.B) {
	body := []byte(`{"object":"list","data":[` +
		`{"id":"zai-org/GLM-5.3","object":"model","owned_by":"alchemy","max_context":262144,"max_output":32768},` +
		`{"id":"moonshotai/Kimi-K3.1-Pro","object":"model","owned_by":"alchemy","max_context":262144,"max_output":65536},` +
		`{"id":"deepseek-ai/DeepSeek-V4.1-Flash-1017","object":"model","owned_by":"alchemy","max_context":131072,"max_output":32768}]}`)
	ids := []string{"alchemy/zai-org/GLM-5.3", "alchemy/moonshotai/Kimi-K3.1-Pro", "alchemy/deepseek-ai/DeepSeek-V4.1-Flash-1017"}
	models := make([]schemas.Model, len(ids))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j, id := range ids {
			models[j] = schemas.Model{ID: id}
		}
		if err := applyListedModelLimits(body, schemas.Alchemy, models); err != nil {
			b.Fatal(err)
		}
	}
}
