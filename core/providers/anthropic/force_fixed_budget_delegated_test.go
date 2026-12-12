package anthropic

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestForceFixedBudgetThinkingOverride_DelegatedRoutes covers the providers that
// reach the Anthropic converter through the shared body builders rather than the
// Anthropic provider itself: Vertex, Azure and Bedrock Mantle, each on Chat and
// Responses, streaming and not. The builders are the last step before the bytes
// go on the wire for these routes, so the override must come out of them intact.
func TestForceFixedBudgetThinkingOverride_DelegatedRoutes(t *testing.T) {
	const wireModelID = "a1b2c3d4e5f6" // opaque resource id; capModel comes from the alias ModelName

	type thinkingBody struct {
		Thinking *struct {
			Type         string `json:"type"`
			BudgetTokens *int   `json:"budget_tokens"`
		} `json:"thinking"`
		OutputConfig *struct {
			Effort *string `json:"effort"`
		} `json:"output_config"`
	}

	build := func(t *testing.T, ctx *schemas.BifrostContext, provider schemas.ModelProvider, api string, streaming bool) thinkingBody {
		t.Helper()
		cfg := AnthropicRequestBuildConfig{Provider: provider, Model: wireModelID, IsStreaming: streaming}
		var (
			body      []byte
			bifrostEr *schemas.BifrostError
		)
		switch api {
		case "chat":
			body, bifrostEr = BuildAnthropicChatRequestBody(ctx, &schemas.BifrostChatRequest{
				Provider: provider,
				Model:    wireModelID,
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("think")}},
				},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: schemas.Ptr(8192),
					Reasoning:           &schemas.ChatReasoning{Effort: schemas.Ptr("high")},
				},
			}, cfg)
		case "responses":
			body, bifrostEr = BuildAnthropicResponsesRequestBody(ctx, &schemas.BifrostResponsesRequest{
				Provider: provider,
				Model:    wireModelID,
				Input:    makeSimpleInput("think"),
				Params: &schemas.ResponsesParameters{
					MaxOutputTokens: schemas.Ptr(8192),
					Reasoning:       &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")},
				},
			}, cfg)
		}
		require.Nil(t, bifrostEr)
		var parsed thinkingBody
		require.NoError(t, json.Unmarshal(body, &parsed))
		require.NotNil(t, parsed.Thinking, "expected thinking in the body: %s", body)
		return parsed
	}

	cases := []struct {
		name       string
		modelName  string
		force      *bool
		wantType   string
		wantBudget bool
		wantEffort bool
	}{
		{"Sonnet4.6_NoOverride_Adaptive", "claude-sonnet-4-6", nil, "adaptive", false, true},
		{"Sonnet4.6_OverrideTrue_BudgetTokens", "claude-sonnet-4-6", schemas.Ptr(true), "enabled", true, false},
		{"Sonnet5_AdaptiveOnly_OverrideTrue_Adaptive", "claude-sonnet-5", schemas.Ptr(true), "adaptive", false, true},
	}

	for _, provider := range []schemas.ModelProvider{schemas.Vertex, schemas.Azure, schemas.BedrockMantle} {
		for _, api := range []string{"chat", "responses"} {
			for _, streaming := range []bool{false, true} {
				route := string(provider) + "_" + api
				if streaming {
					route += "_stream"
				}
				for _, tc := range cases {
					t.Run(route+"/"+tc.name, func(t *testing.T) {
						ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
						defer cancel()
						ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
							Key: "best-claude",
							Config: &schemas.AliasConfig{
								ModelID:                  wireModelID,
								ModelName:                schemas.Ptr(tc.modelName),
								ForceFixedBudgetThinking: tc.force,
							},
						})

						got := build(t, ctx, provider, api, streaming)
						assert.Equal(t, tc.wantType, got.Thinking.Type)
						assert.Equal(t, tc.wantBudget, got.Thinking.BudgetTokens != nil, "budget_tokens presence")
						assert.Equal(t, tc.wantEffort, got.OutputConfig != nil && got.OutputConfig.Effort != nil, "output_config.effort presence")
					})
				}
			}
		}
	}
}
