package anthropic

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Claude 5.6 shares some of 5.5's restrictions and drops others, so every rule that
// once meant "5.5" is checked per version.
func TestClaude5VersionRules(t *testing.T) {
	type want struct{ canDisable, betweenTools, callerSurface, midSystem, effort, effortMantle, effortBedrock bool }
	for model, w := range map[string]want{
		"claude-opus-5":     {canDisable: true, midSystem: true, effort: true},
		"claude-opus-5-5":   {midSystem: true, effort: true, effortMantle: true, effortBedrock: true},
		"claude-opus-5-6":   {midSystem: true, effort: true, effortBedrock: true},
		"claude-opus-5-7":   {midSystem: true, effort: true, effortBedrock: true},
		"claude-sonnet-5":   {canDisable: true},
		"claude-sonnet-5-5": {betweenTools: true, callerSurface: true, midSystem: true, effort: true},
		"claude-sonnet-5-6": {midSystem: true, effort: true, effortBedrock: true},
		"claude-sonnet-5-7": {midSystem: true, effort: true, effortBedrock: true},
		"claude-haiku-5-5":  {canDisable: true, midSystem: true, effort: true},
	} {
		assert.Equal(t, w, want{
			canDisable:    DefaultCanDisableReasoning(model),
			betweenTools:  DefaultSupportsBetweenToolsThinking(model),
			callerSurface: PreservesCallerRequestSurface(model),
			midSystem:     DefaultSupportsMidConversationSystem(schemas.Anthropic, model),
			effort:        DefaultSupportsMidConversationOutputConfig(schemas.Anthropic, model),
			effortMantle:  DefaultSupportsMidConversationOutputConfig(schemas.BedrockMantle, model),
			effortBedrock: DefaultSupportsMidConversationOutputConfig(schemas.Bedrock, model),
		}, model)
	}
}

func TestComputerUseGeneration_ToolsetOnlyModels(t *testing.T) {
	for _, tt := range []struct {
		model              string
		claudeAPI, bedrock string
	}{
		{"claude-opus-5", ComputerUseGen20251124, ComputerUseGen20251124},
		{"claude-sonnet-5", ComputerUseGen20251124, ComputerUseGen20251124},
		{"claude-fable-5-1", ComputerUseGen20251124, ComputerUseGen20251124},
		{"claude-fable-5-20260401", ComputerUseGen20251124, ComputerUseGen20251124},
		{"claude-fable-5-2", ComputerUseGenToolset20260801, ComputerUseGen20251124},
		{"claude-fable-5-3", ComputerUseGenToolset20260801, ComputerUseGen20251124},
		{"claude-opus-5-5", ComputerUseGenToolset20260801, ComputerUseGen20251124},
		{"claude-sonnet-5-5", ComputerUseGenToolset20260801, ComputerUseGen20251124},
		{"claude-haiku-5-5", ComputerUseGenToolset20260801, ComputerUseGen20251124},
		{"claude-opus-5-6", ComputerUseGenToolset20260801, ComputerUseGenToolset20260801},
		{"claude-sonnet-5-6", ComputerUseGenToolset20260801, ComputerUseGenToolset20260801},
	} {
		for provider, want := range map[schemas.ModelProvider]string{
			schemas.Anthropic: tt.claudeAPI, schemas.Vertex: tt.claudeAPI, schemas.Bedrock: tt.bedrock,
		} {
			assert.Equal(t, want, ComputerUseGeneration(schemas.ResolveModelCaps(provider, tt.model)), "%s %s", provider, tt.model)
		}
	}
}

func TestEffortNone_OmitsThinkingWhereItCannotBeDisabled(t *testing.T) {
	for model, disabled := range map[string]bool{
		"claude-opus-5-6": false, "claude-sonnet-5-6": false, "claude-fable-5-2": false, "claude-haiku-5-5": true,
	} {
		t.Run(model, func(t *testing.T) {
			chat, err := ToAnthropicChatRequest(schemas.NewBifrostContext(nil, schemas.NoDeadline), &schemas.BifrostChatRequest{
				Provider: schemas.Anthropic, Model: model,
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: new("hi")},
				}},
				Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: new("none")}},
			})
			require.NoError(t, err)
			responses, err := ToAnthropicResponsesRequest(schemas.NewBifrostContext(nil, schemas.NoDeadline), &schemas.BifrostResponsesRequest{
				Provider: schemas.Anthropic, Model: model,
				Input: []schemas.ResponsesMessage{{
					Role:    new(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")},
				}},
				Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: new("none")}},
			})
			require.NoError(t, err)
			for route, thinking := range map[string]*AnthropicThinking{"chat": chat.Thinking, "responses": responses.Thinking} {
				if disabled {
					require.NotNil(t, thinking, route)
					assert.Equal(t, "disabled", thinking.Type, route)
				} else {
					assert.Nil(t, thinking, route)
				}
			}
		})
	}
}
