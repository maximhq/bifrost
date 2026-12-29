package openai

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSamplingFact_EveryHost pins that a false supports_sampling_params drops temperature
// and top_p whatever host serves the model, and touches nothing else.
func TestSamplingFact_EveryHost(t *testing.T) {
	const model = "house-model"
	yes, no := true, false
	for _, record := range []struct {
		name     string
		caps     *schemas.ModelCapabilities
		stripped bool
	}{
		{"false", &schemas.ModelCapabilities{SupportsSamplingParams: &no}, true},
		{"true", &schemas.ModelCapabilities{SupportsSamplingParams: &yes}, false},
		{"unset", &schemas.ModelCapabilities{}, false},
		{"explicit unsupported_fields outranks it", &schemas.ModelCapabilities{
			SupportsSamplingParams: &no,
			UnsupportedFields:      map[string]bool{schemas.FieldTemperature: false, schemas.FieldTopP: false},
		}, false},
	} {
		for _, host := range []struct{ provider, customBase schemas.ModelProvider }{
			{provider: schemas.OpenAI}, {provider: schemas.Azure}, {provider: schemas.Bedrock}, {provider: schemas.Vertex},
			{provider: schemas.Groq}, {provider: schemas.Mistral}, {provider: schemas.XAI}, {provider: schemas.OpenRouter},
			{provider: "my-gateway", customBase: schemas.OpenAI}, {provider: "my-groq", customBase: schemas.Groq},
		} {
			t.Run(record.name+"/"+string(host.provider), func(t *testing.T) {
				schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, m string) *schemas.ModelCapabilities {
					if m == model {
						return record.caps
					}
					return nil
				})
				t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
				ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
				if host.customBase != "" {
					ctx.SetValue(schemas.BifrostContextKeyIsCustomProvider, true)
					ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, host.customBase)
				}

				chatParams := &schemas.ChatParameters{Temperature: new(0.7), TopP: new(0.9), LogProbs: new(true)}
				chat := ToOpenAIChatRequest(ctx, &schemas.BifrostChatRequest{
					Provider: host.provider, Model: model, Params: chatParams,
					Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
				})
				require.NotNil(t, chat)
				assert.Equal(t, record.stripped, chat.Temperature == nil, "chat temperature")
				assert.Equal(t, record.stripped, chat.TopP == nil, "chat top_p")
				assert.NotNil(t, chat.LogProbs, "the fact does not cover logprobs")
				assert.NotNil(t, chatParams.Temperature, "the caller's params are not mutated")

				responses := ToOpenAIResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
					Provider: host.provider, Model: model,
					Params: &schemas.ResponsesParameters{Temperature: new(0.7), TopP: new(0.9)},
					Input: []schemas.ResponsesMessage{{
						Role:    new(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")},
					}},
				})
				require.NotNil(t, responses)
				assert.Equal(t, record.stripped, responses.Temperature == nil, "responses temperature")
				assert.Equal(t, record.stripped, responses.TopP == nil, "responses top_p")
			})
		}
	}
}
