package bifrost

import (
	"context"
	"net/http"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

const responsesRequiredMessage = "Function tools with reasoning_effort are not supported for gpt-6-luna in /v1/chat/completions. To use function tools, use /v1/responses or set reasoning_effort to 'none'."

// azureResponsesRequiredMessage is the 400 Azure OpenAI returns on its v1 chat route
// for the same shape: it names /v1/chat/completions like OpenAI does.
const azureResponsesRequiredMessage = "Function tools with reasoning_effort are not supported for gpt-6-astra in /v1/chat/completions. To use function tools, use /v1/responses or set reasoning_effort to 'none'."

// chatRejectingProvider fails a chat completion that carries function tools without
// reasoning_effort "none" with chatErr, serves every other chat request, and answers
// the Responses API, recording what reached each endpoint.
type chatRejectingProvider struct {
	stubProvider
	chatErr       *schemas.BifrostError
	chatCalls     int
	servedChat    int
	responsesReqs []*schemas.BifrostResponsesRequest
}

func (p *chatRejectingProvider) rejects(req *schemas.BifrostChatRequest) bool {
	p.chatCalls++
	if req.Params == nil || len(req.Params.Tools) == 0 || (req.Params.Reasoning != nil && req.Params.Reasoning.Effort != nil && *req.Params.Reasoning.Effort == "none") {
		p.servedChat++
		return false
	}
	return true
}

func (p *chatRejectingProvider) ChatCompletion(_ *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if p.rejects(req) {
		return nil, p.chatErr
	}
	answer := schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("12:00")}}
	return &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &answer}}}}, nil
}

func (p *chatRejectingProvider) ChatCompletionStream(_ *schemas.BifrostContext, _ schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if p.rejects(req) {
		return nil, p.chatErr
	}
	return nil, nil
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
// the Responses API with its tools, reasoning effort and user, without being stored
// unless the caller asked for it. Later chat requests of that shape for the same
// provider and model go there directly; its other chat requests stay on chat.
func TestDispatchChat_ReplaysThroughResponsesWhenProviderRequiresIt(t *testing.T) {
	for _, tc := range []struct {
		provider schemas.ModelProvider
		message  string
	}{{schemas.OpenAI, responsesRequiredMessage}, {schemas.Azure, azureResponsesRequiredMessage}} {
		for _, stream := range []bool{false, true} {
			t.Run(string(tc.provider)+"/"+map[bool]string{false: "sync", true: "stream"}[stream], func(t *testing.T) {
				provider := &chatRejectingProvider{stubProvider: stubProvider{key: tc.provider}, chatErr: badRequestError(tc.message)}
				client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
				dispatch := func(req *schemas.BifrostChatRequest) (bool, *schemas.BifrostError) {
					req.Provider = tc.provider
					return dispatchChatRequest(t, client, provider, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req, stream)
				}

				withUser := toolReasoningChatRequest()
				withUser.Params.User = new("u123")
				converted, bifrostErr := dispatch(withUser)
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
				require.NotNil(t, params.Store, "the replay keeps the chat default of not storing")
				require.False(t, *params.Store)
				require.Nil(t, withUser.Params.Store, "the caller's request is not modified")

				learnedWithUser := toolReasoningChatRequest()
				learnedWithUser.Params.User = new("u123")
				converted, bifrostErr = dispatch(learnedWithUser)
				require.Nil(t, bifrostErr)
				require.True(t, converted)
				require.Equal(t, 1, provider.chatCalls, "a learned model skips the rejected chat call")
				require.Len(t, provider.responsesReqs, 2)
				params = provider.responsesReqs[1].Params
				require.NotNil(t, params.User, "the learned path keeps the caller's user identifier")
				require.Equal(t, "u123", *params.User)
				require.NotNil(t, params.Store)
				require.False(t, *params.Store, "the learned path keeps the chat default of not storing")

				// An explicit store reaches the Responses API as sent.
				stored := toolReasoningChatRequest()
				stored.Params.Store = new(true)
				converted, bifrostErr = dispatch(stored)
				require.Nil(t, bifrostErr)
				require.True(t, converted)
				require.Len(t, provider.responsesReqs, 3)
				require.True(t, *provider.responsesReqs[2].Params.Store)

				// A parameter the Responses API cannot carry keeps the request on chat.
				withStop := toolReasoningChatRequest()
				withStop.Params.Stop = []string{"END"}
				_, bifrostErr = dispatch(withStop)
				require.Same(t, provider.chatErr, bifrostErr)
				require.Equal(t, 2, provider.chatCalls)
				require.Len(t, provider.responsesReqs, 3)
			})
		}
	}
}

// Once a model is learned, only its chat requests with the rejected shape (function
// tools without reasoning_effort "none") go through Responses; a request without
// tools, or with reasoning turned off, stays on chat, which serves it.
func TestDispatchChat_LearnedModelConvertsOnlyTheRejectedShape(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "stream"}[stream], func(t *testing.T) {
			provider := &chatRejectingProvider{stubProvider: stubProvider{key: schemas.OpenAI}, chatErr: badRequestError(responsesRequiredMessage)}
			client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
			client.learnResponsesOnlyChatModel(schemas.OpenAI, "gpt-6-luna")
			dispatch := func(req *schemas.BifrostChatRequest) bool {
				converted, bifrostErr := dispatchChatRequest(t, client, provider, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req, stream)
				require.Nil(t, bifrostErr)
				return converted
			}

			plain := toolReasoningChatRequest()
			plain.Params.Tools = nil
			noReasoning := toolReasoningChatRequest()
			noReasoning.Params.Reasoning.Effort = new("none")
			for _, req := range []*schemas.BifrostChatRequest{plain, noReasoning} {
				require.False(t, dispatch(req), "chat serves a request without the rejected shape")
			}
			require.Equal(t, 2, provider.servedChat)
			require.Empty(t, provider.responsesReqs)

			defaultEffort := toolReasoningChatRequest()
			defaultEffort.Params.Reasoning = nil
			for _, req := range []*schemas.BifrostChatRequest{toolReasoningChatRequest(), defaultEffort} {
				require.True(t, dispatch(req), "the rejected shape goes straight to Responses")
			}
			require.Equal(t, 2, provider.chatCalls, "no chat call for the rejected shape")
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
