package bifrost

import (
	"context"
	"net/http"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

const responsesRequiredMessage = "Function tools with reasoning_effort are not supported for gpt-6-luna in /v1/chat/completions. To use function tools, use /v1/responses or set reasoning_effort to 'none'."

// chatRejectingProvider fails every chat completion with chatErr and answers the
// Responses API, recording what reached each endpoint.
type chatRejectingProvider struct {
	stubProvider
	chatErr       *schemas.BifrostError
	chatCalls     int
	responsesReqs []*schemas.BifrostResponsesRequest
}

func (p *chatRejectingProvider) ChatCompletion(*schemas.BifrostContext, schemas.Key, *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.chatCalls++
	return nil, p.chatErr
}

func (p *chatRejectingProvider) ChatCompletionStream(*schemas.BifrostContext, schemas.PostHookRunner, func(context.Context), schemas.Key, *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.chatCalls++
	return nil, p.chatErr
}

func (p *chatRejectingProvider) Responses(_ *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	p.responsesReqs = append(p.responsesReqs, req)
	answer := schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("12:00")}}
	return &schemas.BifrostResponsesResponse{Status: new(schemas.ResponsesResponseStatusCompleted), Output: answer.ToResponsesMessages()}, nil
}

func (p *chatRejectingProvider) ResponsesStream(ctx *schemas.BifrostContext, runner schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, req *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.responsesReqs = append(p.responsesReqs, req)
	runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: new("12:00")}}, nil)
	return nil, nil
}

func badRequestError(message string) *schemas.BifrostError {
	return &schemas.BifrostError{StatusCode: new(http.StatusBadRequest), Error: &schemas.ErrorField{Message: message}}
}

// toolReasoningChatRequest is the request shape the provider rejects on Chat
// Completions: a function tool together with reasoning_effort.
func toolReasoningChatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-6-luna",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("What time is it?")}}},
		Params: &schemas.ChatParameters{
			Reasoning: &schemas.ChatReasoning{Effort: new("xhigh")},
			Tools:     []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "get_time"}}},
		},
	}
}

// dispatchChatRequest sends req as a chat completion or stream and reports whether
// the caller received a chat answer converted from the Responses API.
func dispatchChatRequest(t *testing.T, client *Bifrost, provider schemas.Provider, ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest, stream bool) (bool, *schemas.BifrostError) {
	t.Helper()
	if !stream {
		resp, bifrostErr := client.dispatchChat(ctx, provider, &schemas.ProviderConfig{}, schemas.Key{}, req, req)
		if bifrostErr != nil {
			return false, bifrostErr
		}
		require.NotEmpty(t, resp.Choices)
		return resp.ExtraFields.ConvertedRequestType == schemas.ResponsesRequest, nil
	}
	converted := false
	runner := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if result != nil && result.ChatResponse != nil && result.ChatResponse.ExtraFields.ConvertedRequestType == schemas.ResponsesRequest {
			converted = true
		}
		return result, bifrostErr
	}
	_, bifrostErr := client.dispatchChatStream(ctx, provider, &schemas.ProviderConfig{}, schemas.Key{}, req, runner, nil)
	return converted, bifrostErr
}

// A chat request the provider rejects with "use /v1/responses" is replayed through
// the Responses API with its tools and reasoning effort, and later chat requests for
// the same provider and model go there directly.
func TestDispatchChat_ReplaysThroughResponsesWhenProviderRequiresIt(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "stream"}[stream], func(t *testing.T) {
			provider := &chatRejectingProvider{stubProvider: stubProvider{key: schemas.OpenAI}, chatErr: badRequestError(responsesRequiredMessage)}
			client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}

			withUser := toolReasoningChatRequest()
			withUser.Params.User = new("u123")
			converted, bifrostErr := dispatchChatRequest(t, client, provider, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), withUser, stream)
			require.Nil(t, bifrostErr)
			require.True(t, converted, "the caller gets the Responses answer as chat")
			require.Equal(t, 1, provider.chatCalls)
			require.Len(t, provider.responsesReqs, 1)
			params := provider.responsesReqs[0].Params
			require.Len(t, params.Tools, 1)
			require.Equal(t, "get_time", *params.Tools[0].Name)
			require.NotNil(t, params.Reasoning)
			require.Equal(t, "xhigh", *params.Reasoning.Effort)
			require.NotNil(t, params.User, "the caller's user identifier survives the replay")
			require.Equal(t, "u123", *params.User)

			learnedWithUser := toolReasoningChatRequest()
			learnedWithUser.Params.User = new("u123")
			converted, bifrostErr = dispatchChatRequest(t, client, provider, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), learnedWithUser, stream)
			require.Nil(t, bifrostErr)
			require.True(t, converted)
			require.Equal(t, 1, provider.chatCalls, "a learned model skips the rejected chat call")
			require.Len(t, provider.responsesReqs, 2)
			require.NotNil(t, provider.responsesReqs[1].Params.User, "the learned path keeps the caller's user identifier")
			require.Equal(t, "u123", *provider.responsesReqs[1].Params.User)

			// A parameter the Responses API cannot carry keeps the request on chat.
			withStop := toolReasoningChatRequest()
			withStop.Params.Stop = []string{"END"}
			_, bifrostErr = dispatchChatRequest(t, client, provider, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), withStop, stream)
			require.Same(t, provider.chatErr, bifrostErr)
			require.Equal(t, 2, provider.chatCalls)
			require.Len(t, provider.responsesReqs, 2)
		})
	}
}

// The provider's error reaches the caller unchanged, and nothing is learned, when the
// error is unrelated or the Responses conversion would change what the caller asked for.
func TestDispatchChat_KeepsProviderErrorWhenReplayDoesNotApply(t *testing.T) {
	cases := []struct {
		name     string
		provider schemas.ModelProvider
		message  string
		prepare  func(*schemas.BifrostContext, *schemas.BifrostChatRequest)
	}{
		{name: "unrelated 400", provider: schemas.OpenAI, message: "Unsupported value: 'reasoning_effort' does not support 'max' with this model."},
		{name: "param without a Responses equivalent", provider: schemas.OpenAI, message: responsesRequiredMessage, prepare: func(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) {
			req.Params.Seed = new(7)
		}},
		{name: "raw request body", provider: schemas.OpenAI, message: responsesRequiredMessage, prepare: func(ctx *schemas.BifrostContext, _ *schemas.BifrostChatRequest) {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		}},
		{name: "provider without a native Responses API", provider: schemas.Groq, message: responsesRequiredMessage},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/sync", true: "/stream"}[stream], func(t *testing.T) {
				provider := &chatRejectingProvider{stubProvider: stubProvider{key: tc.provider}, chatErr: badRequestError(tc.message)}
				client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				req := toolReasoningChatRequest()
				req.Provider = tc.provider
				if tc.prepare != nil {
					tc.prepare(ctx, req)
				}

				_, bifrostErr := dispatchChatRequest(t, client, provider, ctx, req, stream)
				require.Same(t, provider.chatErr, bifrostErr)
				require.Equal(t, 1, provider.chatCalls)
				require.Empty(t, provider.responsesReqs)
				_, learned := client.responsesOnlyChatModels.Load(responsesOnlyChatModel{tc.provider, req.Model})
				require.False(t, learned)
			})
		}
	}
}

// BenchmarkDispatchChat is what one chat dispatch costs on each path. "chat" is the
// common case, nothing learned, which reads one flag; "chat-other-learned" is a model
// nothing was learned for once another model was, which pays one lookup in the
// learned set; "marked" is a request the compat plugin already marked for the
// Responses conversion; "learned" is a model whose chat requests go through
// Responses, which costs the conversion plus the lookup.
func BenchmarkDispatchChat(b *testing.B) {
	b.Run("chat", func(b *testing.B) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		provider := &chatCapturingProvider{stubProvider: stubProvider{key: schemas.OpenAI}}
		client := &Bifrost{}
		req := toolReasoningChatRequest()
		b.ReportAllocs()
		for b.Loop() {
			if _, bifrostErr := client.dispatchChat(ctx, provider, &schemas.ProviderConfig{}, schemas.Key{}, req, req); bifrostErr != nil {
				b.Fatal(bifrostErr.Error.Message)
			}
		}
	})
	b.Run("chat-other-learned", func(b *testing.B) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		provider := &chatCapturingProvider{stubProvider: stubProvider{key: schemas.OpenAI}}
		client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
		client.learnResponsesOnlyChatModel(schemas.OpenAI, "gpt-6-sol")
		req := toolReasoningChatRequest()
		b.ReportAllocs()
		for b.Loop() {
			if _, bifrostErr := client.dispatchChat(ctx, provider, &schemas.ProviderConfig{}, schemas.Key{}, req, req); bifrostErr != nil {
				b.Fatal(bifrostErr.Error.Message)
			}
		}
	})
	b.Run("marked", func(b *testing.B) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
		provider := &chatRejectingProvider{stubProvider: stubProvider{key: schemas.OpenAI}, chatErr: badRequestError(responsesRequiredMessage)}
		client := &Bifrost{}
		req := toolReasoningChatRequest()
		b.ReportAllocs()
		for b.Loop() {
			provider.responsesReqs = provider.responsesReqs[:0]
			if _, bifrostErr := client.dispatchChat(ctx, provider, &schemas.ProviderConfig{}, schemas.Key{}, req, req); bifrostErr != nil {
				b.Fatal(bifrostErr.Error.Message)
			}
		}
	})
	b.Run("learned", func(b *testing.B) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		provider := &chatRejectingProvider{stubProvider: stubProvider{key: schemas.OpenAI}, chatErr: badRequestError(responsesRequiredMessage)}
		client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
		req := toolReasoningChatRequest()
		client.learnResponsesOnlyChatModel(schemas.OpenAI, req.Model)
		b.ReportAllocs()
		for b.Loop() {
			provider.responsesReqs = provider.responsesReqs[:0]
			if _, bifrostErr := client.dispatchChat(ctx, provider, &schemas.ProviderConfig{}, schemas.Key{}, req, req); bifrostErr != nil {
				b.Fatal(bifrostErr.Error.Message)
			}
		}
	})
}
