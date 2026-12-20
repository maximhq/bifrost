package bifrost

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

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
	// responsesFailures makes the first Responses calls fail with a 503.
	responsesFailures int
}

// failResponses records a Responses request and reports the 503 it fails with
// while responsesFailures lasts.
func (p *chatRejectingProvider) failResponses(req *schemas.BifrostResponsesRequest) *schemas.BifrostError {
	p.responsesReqs = append(p.responsesReqs, req)
	if p.responsesFailures == 0 {
		return nil
	}
	p.responsesFailures--
	return &schemas.BifrostError{StatusCode: new(http.StatusServiceUnavailable), Error: &schemas.ErrorField{Message: "upstream unavailable"}}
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
	if bifrostErr := p.failResponses(req); bifrostErr != nil {
		return nil, bifrostErr
	}
	answer := schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("12:00")}}
	return &schemas.BifrostResponsesResponse{Status: new(schemas.ResponsesResponseStatusCompleted), Output: answer.ToResponsesMessages()}, nil
}

func (p *chatRejectingProvider) ResponsesStream(ctx *schemas.BifrostContext, runner schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, req *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if bifrostErr := p.failResponses(req); bifrostErr != nil {
		return nil, bifrostErr
	}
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
		{name: "named message", provider: schemas.OpenAI, message: responsesRequiredMessage, prepare: func(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) {
			req.Input[0].Name = new("alice")
		}},
		{name: "chat-only param via extra params", provider: schemas.OpenAI, message: responsesRequiredMessage, prepare: func(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) {
			req.Params.ExtraParams = map[string]interface{}{"seed": 7}
		}},
		{name: "assistant message with content and refusal", provider: schemas.OpenAI, message: responsesRequiredMessage, prepare: func(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) {
			req.Input = append(req.Input,
				schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("It is noon.")}, ChatAssistantMessage: &schemas.ChatAssistantMessage{Refusal: new("")}},
				schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("And now?")}})
		}},
		{name: "refusal-only assistant message", provider: schemas.OpenAI, message: responsesRequiredMessage, prepare: func(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) {
			req.Input = append(req.Input,
				schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{Refusal: new("I can't help with that.")}},
				schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("And now?")}})
		}},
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

// A replayed request whose Responses attempt fails and is retried sends store=false
// on every Responses attempt when the caller left store unset, and the caller's
// store when it was set. The custom tool case is a request the learned routing does
// not match, so the retry relies on the replay's marker alone.
func TestDispatchChat_ReplayRetriesKeepChatStoreDefault(t *testing.T) {
	functionTool := toolReasoningChatRequest
	customTool := func() *schemas.BifrostChatRequest {
		req := toolReasoningChatRequest()
		req.Params.Tools = []schemas.ChatTool{{Type: schemas.ChatToolTypeCustom, Custom: &schemas.ChatToolCustom{Name: "apply_patch"}}}
		return req
	}
	for _, stream := range []bool{false, true} {
		for name, build := range map[string]func() *schemas.BifrostChatRequest{"function tool": functionTool, "custom tool": customTool} {
			for _, store := range []*bool{nil, new(true)} {
				t.Run(map[bool]string{false: "sync/", true: "stream/"}[stream]+name+map[bool]string{false: "/store unset", true: "/store set"}[store != nil], func(t *testing.T) {
					provider := &chatRejectingProvider{stubProvider: stubProvider{key: schemas.OpenAI}, chatErr: badRequestError(responsesRequiredMessage), responsesFailures: 1}
					client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
					ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
					ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
					req := build()
					req.Params.Store = store
					handler := func(schemas.Key) (bool, *schemas.BifrostError) {
						return dispatchChatRequest(t, client, provider, ctx, req, stream)
					}

					converted, bifrostErr := executeRequestWithRetries(ctx, createTestConfig(1, time.Millisecond, time.Millisecond), handler, nil, schemas.ChatCompletionRequest, schemas.OpenAI, req.Model, nil, client.logger)
					require.Nil(t, bifrostErr)
					require.True(t, converted, "the retried Responses attempt answers the caller")
					require.Len(t, provider.responsesReqs, 2, "the 503 Responses attempt is retried")
					for i, sent := range provider.responsesReqs {
						require.NotNil(t, sent.Params.Store, "Responses attempt %d", i)
						require.Equal(t, store != nil, *sent.Params.Store, "Responses attempt %d", i)
					}
					require.Equal(t, store, req.Params.Store, "the caller's request is not modified")
				})
			}
		}
	}
}

// A replay decides only for the request that was rejected: later requests on the
// same context (agent mode reuses it across turns) are decided on their own, so a
// turn the Responses API cannot carry, or one chat serves, stays on chat.
func TestDispatchChat_ReplayDoesNotCarryToLaterRequests(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "stream"}[stream], func(t *testing.T) {
			provider := &chatRejectingProvider{stubProvider: stubProvider{key: schemas.OpenAI}, chatErr: badRequestError(responsesRequiredMessage)}
			client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

			converted, bifrostErr := dispatchChatRequest(t, client, provider, ctx, toolReasoningChatRequest(), stream)
			require.Nil(t, bifrostErr)
			require.True(t, converted)
			require.Len(t, provider.responsesReqs, 1)

			withStop := toolReasoningChatRequest()
			withStop.Params.Stop = []string{"END"}
			named := toolReasoningChatRequest()
			named.Input[0].Name = new("alice")
			for _, req := range []*schemas.BifrostChatRequest{withStop, named} {
				_, bifrostErr = dispatchChatRequest(t, client, provider, ctx, req, stream)
				require.Same(t, provider.chatErr, bifrostErr, "a later turn the Responses API cannot carry keeps the provider's error")
			}
			plain := toolReasoningChatRequest()
			plain.Params.Tools = nil
			converted, bifrostErr = dispatchChatRequest(t, client, provider, ctx, plain, stream)
			require.Nil(t, bifrostErr)
			require.False(t, converted, "a later turn chat serves stays on chat")
			require.Equal(t, 1, provider.servedChat)
			require.Len(t, provider.responsesReqs, 1, "no later turn reached the Responses API")
		})
	}
}

// A replayed chat answer is backfilled from the request like every other chat
// answer, so a Responses body without model or created_at still names the model.
func TestDispatchChat_ReplayedResponseBackfillsFromRequest(t *testing.T) {
	provider := &chatRejectingProvider{stubProvider: stubProvider{key: schemas.OpenAI}, chatErr: badRequestError(responsesRequiredMessage)}
	client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
	req := toolReasoningChatRequest()
	resp, bifrostErr := client.dispatchChat(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), provider, &schemas.ProviderConfig{}, schemas.Key{}, req, req)
	require.Nil(t, bifrostErr)
	require.Equal(t, schemas.ResponsesRequest, resp.ExtraFields.ConvertedRequestType)
	require.Equal(t, "gpt-6-luna", resp.Model)
	require.Equal(t, "chat.completion", resp.Object)
	require.NotZero(t, resp.Created)
}

// A retry that resolves the replayed request to another model (a key rotation to a
// key with a different alias) is decided like any other request: it goes to chat
// first instead of being forced through Responses for a model nothing was learned for.
func TestDispatchChat_ReplayDoesNotCoverARetryOnAnotherModel(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "stream"}[stream], func(t *testing.T) {
			provider := &chatRejectingProvider{stubProvider: stubProvider{key: schemas.OpenAI}, chatErr: badRequestError(responsesRequiredMessage)}
			client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := toolReasoningChatRequest()

			converted, bifrostErr := dispatchChatRequest(t, client, provider, ctx, req, stream)
			require.Nil(t, bifrostErr)
			require.True(t, converted)
			require.Equal(t, 1, provider.chatCalls)

			// Same model: the retry stays on the replay without a chat call.
			converted, bifrostErr = dispatchChatRequest(t, client, provider, ctx, req, stream)
			require.Nil(t, bifrostErr)
			require.True(t, converted)
			require.Equal(t, 1, provider.chatCalls)

			// What BifrostRequest.SetModel does on a rotation: the same object, another model.
			(&schemas.BifrostRequest{ChatRequest: req}).SetModel("gpt-6-luna-eu")
			_, bifrostErr = dispatchChatRequest(t, client, provider, ctx, req, stream)
			require.Nil(t, bifrostErr)
			require.Equal(t, 2, provider.chatCalls, "the rotated model is tried on chat first")
		})
	}
}

func TestDispatchChat_ReplaysFilteredCustomProviderRequest(t *testing.T) {
	for _, stream := range []bool{false, true} {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.OpenAI)
		req := toolReasoningChatRequest()
		req.Provider = "custom-openai"
		req.ParamsBeforeCompat = &schemas.ChatParameters{Seed: new(7)}
		provider := &chatRejectingProvider{stubProvider: stubProvider{key: req.Provider}, chatErr: badRequestError(responsesRequiredMessage)}
		client := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
		converted, err := dispatchChatRequest(t, client, provider, ctx, req, stream)
		require.Nil(t, err)
		require.True(t, converted)
		require.Len(t, provider.responsesReqs, 1)
	}
}

// Every ChatParameters field is either one ToResponsesRequest carries, which a
// sample value shows converts, or it keeps the request on chat. A field added to
// ChatParameters later takes the second branch until it is added to the allowlist.
func TestChatParamsConvertLosslessly_AllowlistsEveryField(t *testing.T) {
	var responseFormat interface{} = map[string]interface{}{"type": "json_object"}
	carried := map[string]func(*schemas.ChatParameters){
		"LogProbs": nil, "MaxCompletionTokens": nil, "Metadata": nil, "ParallelToolCalls": nil,
		"PromptCacheKey": nil, "PromptCacheRetention": nil, "PromptCacheOptions": nil, "SafetyIdentifier": nil,
		"ServiceTier": nil, "Store": nil, "Temperature": nil, "TopLogProbs": nil, "TopP": nil,
		"ToolChoice": nil, "User": nil, "Verbosity": nil, "Reasoning": nil, "StreamOptions": nil,
		"N":              func(p *schemas.ChatParameters) { p.N = new(1) },
		"ResponseFormat": func(p *schemas.ChatParameters) { p.ResponseFormat = &responseFormat },
		"Modalities":     func(p *schemas.ChatParameters) { p.Modalities = []string{"text"} },
		"Tools": func(p *schemas.ChatParameters) {
			p.Tools = []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "get_time"}}}
		},
	}
	fields := reflect.TypeOf(schemas.ChatParameters{})
	for i := 0; i < fields.NumField(); i++ {
		field := fields.Field(i)
		t.Run(field.Name, func(t *testing.T) {
			var p schemas.ChatParameters
			value := reflect.ValueOf(&p).Elem().Field(i)
			switch field.Type.Kind() {
			case reflect.Pointer:
				value.Set(reflect.New(field.Type.Elem()))
			case reflect.Slice:
				value.Set(reflect.MakeSlice(field.Type, 1, 1))
			case reflect.Map:
				m := reflect.MakeMap(field.Type)
				m.SetMapIndex(reflect.New(field.Type.Key()).Elem(), reflect.New(field.Type.Elem()).Elem())
				value.Set(m)
			default:
				t.Fatalf("no sample for a %s field; extend the test", field.Type.Kind())
			}
			set, isCarried := carried[field.Name]
			if !isCarried {
				require.False(t, chatParamsConvertLosslessly(&p), "%s is not carried by ToResponsesRequest, so it must keep the request on chat", field.Name)
				return
			}
			if set != nil {
				p = schemas.ChatParameters{}
				set(&p)
			}
			require.True(t, chatParamsConvertLosslessly(&p), "%s is carried by ToResponsesRequest", field.Name)
		})
	}
}

// An empty slice or map is omitted on the wire, so it counts as unset; a non-empty
// one still keeps the request on chat.
func TestChatParamsConvertLosslessly_EmptyCollectionsAreUnset(t *testing.T) {
	require.True(t, chatParamsConvertLosslessly(&schemas.ChatParameters{Stop: []string{}, Modalities: []string{}, MCPServers: []schemas.ChatMCPServer{}}))
	require.False(t, chatParamsConvertLosslessly(&schemas.ChatParameters{Stop: []string{"END"}}))
}

// Only message shapes ToResponsesMessages keeps whole are converted.
func TestChatMessageConvertsLosslessly(t *testing.T) {
	text := func(s string) *schemas.ChatMessageContent { return &schemas.ChatMessageContent{ContentStr: new(s)} }
	blocks := func(b ...schemas.ChatContentBlock) *schemas.ChatMessageContent {
		return &schemas.ChatMessageContent{ContentBlocks: b}
	}
	for _, tc := range []struct {
		name    string
		message schemas.ChatMessage
		want    bool
	}{
		{"user text", schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: text("hi")}, true},
		{"user image", schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: blocks(schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "https://example.com/a.png"}})}, true},
		{"user image by file id", schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: blocks(schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{FileID: new("file-1")}})}, false},
		{"user audio", schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: blocks(schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeInputAudio, InputAudio: &schemas.ChatInputAudio{Data: "AAAA"}})}, false},
		{"named user", schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Name: new("alice"), Content: text("hi")}, false},
		{"system image", schemas.ChatMessage{Role: schemas.ChatMessageRoleSystem, Content: blocks(schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "https://example.com/a.png"}})}, false},
		{"assistant text", schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: text("noon")}, true},
		{"assistant refusal", schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{Refusal: new("no")}}, false},
		{"assistant text and refusal", schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: text("noon"), ChatAssistantMessage: &schemas.ChatAssistantMessage{Refusal: new("")}}, false},
		{"assistant audio", schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: text("noon"), ChatAssistantMessage: &schemas.ChatAssistantMessage{Audio: &schemas.ChatAudioMessageAudio{}}}, false},
		{"tool text", schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: text("12:00"), ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: new("call_1")}}, true},
		{"assistant tool calls", schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{ID: new("call_1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: new("get_time")}}}}}, true},
		{"assistant refusal and tool calls", schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{Refusal: new("no"), ToolCalls: []schemas.ChatAssistantMessageToolCall{{ID: new("call_1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: new("get_time")}}}}}, false},
		{"tool image", schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: blocks(schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "https://example.com/a.png"}}), ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: new("call_1")}}, true},
		{"tool image by file id", schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: blocks(schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{FileID: new("file-1")}}), ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: new("call_1")}}, false},
		{"tool text with breakpoint", schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: blocks(schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: new("12:00"), PromptCacheBreakpoint: &schemas.PromptCacheBreakpoint{Mode: new("explicit")}}), ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: new("call_1")}}, false},
		{"tool audio", schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: blocks(schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeInputAudio, InputAudio: &schemas.ChatInputAudio{Data: "AAAA"}}), ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: new("call_1")}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, chatMessageConvertsLosslessly(&tc.message))
		})
	}
}
