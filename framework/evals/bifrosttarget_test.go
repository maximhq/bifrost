package evals

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A model target sends every parameter it was given: a field ChatParameters does not
// declare goes in ExtraParams, and the legacy max_tokens becomes max_completion_tokens.
func TestBifrostModelCallerKeepsUnknownParameters(t *testing.T) {
	var gotReq *schemas.BifrostChatRequest
	var passthrough any
	chat := func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		gotReq = req
		passthrough = ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams)
		return chatReply("fine", "stop", nil), nil
	}
	params := map[string]any{"temperature": 0.5, "min_p": 0.1, "chat_template_args": map[string]any{"thinking": true}, "max_tokens": float64(64)}
	_, err := NewBifrostModelCaller(chat, nil, BifrostJudgeOptions{})(WithKeyID(context.Background(), "k"), ModelCallRequest{Provider: "openai", Model: "m", Params: params})
	require.NoError(t, err)
	require.NotNil(t, gotReq.Params)
	require.NotNil(t, gotReq.Params.Temperature)
	assert.InDelta(t, 0.5, *gotReq.Params.Temperature, 1e-9)
	assert.Equal(t, map[string]any{"min_p": 0.1, "chat_template_args": map[string]any{"thinking": true}}, gotReq.Params.ExtraParams)
	require.NotNil(t, gotReq.Params.MaxCompletionTokens)
	assert.Equal(t, 64, *gotReq.Params.MaxCompletionTokens)
	// The extras reach the provider body, as they do on the chat completions endpoint.
	assert.Equal(t, true, passthrough)
}

// A model target with no parameters still sends a chat request that has a parameters value, with
// nothing set on it, and a target that has parameters keeps exactly those.
func TestBifrostModelCallerSendsEmptyParametersForATargetWithNone(t *testing.T) {
	var gotReq *schemas.BifrostChatRequest
	chat := func(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		gotReq = req
		return chatReply("fine", "stop", nil), nil
	}
	call := NewBifrostModelCaller(chat, nil, BifrostJudgeOptions{})
	ctx := WithKeyID(context.Background(), "k")

	_, err := call(ctx, ModelCallRequest{Provider: "openai", Model: "m"})
	require.NoError(t, err)
	require.NotNil(t, gotReq.Params, "a request with no target parameters still has a parameters value")
	assert.Equal(t, schemas.ChatParameters{}, *gotReq.Params, "and nothing is set on it")

	_, err = call(ctx, ModelCallRequest{Provider: "openai", Model: "m", Params: map[string]any{"temperature": 0.25}})
	require.NoError(t, err)
	require.NotNil(t, gotReq.Params)
	require.NotNil(t, gotReq.Params.Temperature)
	assert.InDelta(t, 0.25, *gotReq.Params.Temperature, 1e-9)
	assert.Nil(t, gotReq.Params.MaxCompletionTokens, "only the supplied parameters are set")
}

// An explicit max_completion_tokens wins over the legacy max_tokens, which is then dropped.
func TestDecodeChatParamsPrefersMaxCompletionTokens(t *testing.T) {
	params, err := decodeChatParams(map[string]any{"max_completion_tokens": 10, "max_tokens": 99, "reasoning_effort": "low"}, nil)
	require.NoError(t, err)
	require.NotNil(t, params.MaxCompletionTokens)
	assert.Equal(t, 10, *params.MaxCompletionTokens)
	assert.Empty(t, params.ExtraParams, "known and synthetic keys stay out of ExtraParams")
	require.NotNil(t, params.Reasoning)
	assert.Equal(t, "low", *params.Reasoning.Effort)
}
