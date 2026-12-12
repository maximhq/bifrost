package omlx_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/omlx"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/providers/typesafe"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/providers/vllm"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func TestOmlx(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("OMLX_BASE_URL")) == "" {
		t.Skip("Skipping oMLX tests because OMLX_BASE_URL is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	// Live suite wiring lives in internal/llmtests/account.go (omlx case with
	// OmlxKeyConfig.URL from env.OMLX_BASE_URL). The chat model must be served
	// by the target instance; override the Qwen/Qwen3-4B default with
	// OMLX_CHAT_MODEL. The unit tests further down need no live server.
	chatModel := "Qwen/Qwen3-4B"
	if m := strings.TrimSpace(os.Getenv("OMLX_CHAT_MODEL")); m != "" {
		chatModel = m
	}
	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:       schemas.Omlx,
		ChatModel:      chatModel,
		TextModel:      "", // server-dependent; enable per deployment
		EmbeddingModel: "", // server-dependent; enable per deployment
		Scenarios: llmtests.TestScenarios{
			TextCompletion:             false,
			SimpleChat:                 true,
			CompletionStream:           true,
			MultiTurnConversation:      true,
			ToolCalls:                  true,
			ToolCallsStreaming:         true,
			MultipleToolCalls:          true,
			MultipleToolCallsStreaming: true,
			End2EndToolCalling:         true,
			AutomaticFunctionCall:      true,
			ImageURL:                   false,
			ImageBase64:                false,
			MultipleImages:             false,
			FileBase64:                 false,
			FileURL:                    false,
			CompleteEnd2End:            true,
			Embedding:                  false,
			ListModels:                 true,
		},
	}

	t.Run("OmlxTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

const omlxChatResponseBody = `{
	"id": "chatcmpl-test",
	"object": "chat.completion",
	"created": 1234567890,
	"model": "Qwen/Qwen3-4B",
	"choices": [{
		"index": 0,
		"message": {"role": "assistant", "content": "Hello!"},
		"finish_reason": "stop"
	}],
	"usage": {"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8}
}`

func newTestOmlxProvider(t *testing.T, baseURL string) *omlx.OmlxProvider {
	t.Helper()
	provider, err := omlx.NewOmlxProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: baseURL, DefaultRequestTimeoutInSeconds: 30},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	return provider
}

// omlxTestKey builds a key aimed at the given server. The omlx provider takes
// each request's server URL from the key's omlx_key_config.url (there is no
// provider-level fallback), so mock-server tests must set it.
func omlxTestKey(url string) schemas.Key {
	return schemas.Key{OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(url)}}
}

func omlxUserChatRequest(provider schemas.ModelProvider, extra map[string]interface{}) *schemas.BifrostChatRequest {
	hello := "Hello"
	req := &schemas.BifrostChatRequest{
		Provider: provider,
		Model:    "Qwen/Qwen3-4B",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: &hello},
			},
		},
		Params: &schemas.ChatParameters{ExtraParams: extra},
	}
	if extra == nil {
		req.Params = &schemas.ChatParameters{}
	}
	return req
}

// GetProviderKey identifies the provider as omlx, so registrations, keys and
// error payloads all agree on the name.
func TestOmlxGetProviderKey(t *testing.T) {
	t.Parallel()
	provider := newTestOmlxProvider(t, "")
	require.Equal(t, schemas.Omlx, provider.GetProviderKey())
}

// The resolved key URL has its trailing slash trimmed, so request paths are
// joined once: a chat request lands on /v1/chat/completions, not
// //v1/chat/completions.
func TestNewOmlxProvider_TrimsTrailingSlash(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxChatResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL+"/")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, bifrostErr := provider.ChatCompletion(ctx, omlxTestKey(server.URL+"/"), omlxUserChatRequest(schemas.Omlx, nil))
	require.Nil(t, bifrostErr)

	mu.Lock()
	path := gotPath
	mu.Unlock()
	require.Equal(t, "/v1/chat/completions", path)
	require.Len(t, resp.Choices, 1)
}

// With no key URL there is nothing to resolve, so requests fail locally with a
// configuration error instead of dialing an empty host.
func TestOmlxMissingBaseURLFailsBeforeNetwork(t *testing.T) {
	t.Parallel()
	provider := newTestOmlxProvider(t, "")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	_, bifrostErr := provider.ChatCompletion(ctx, schemas.Key{}, omlxUserChatRequest(schemas.Omlx, nil))
	require.NotNil(t, bifrostErr)
	require.Contains(t, bifrostErr.Error.Message, "no server URL configured")

	_, bifrostErr = provider.Decision(ctx, schemas.Key{}, newOmlxDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")}))
	require.NotNil(t, bifrostErr)
	require.Contains(t, bifrostErr.Error.Message, "no server URL configured")

	_, bifrostErr = provider.ListModels(ctx, []schemas.Key{{}}, &schemas.BifrostListModelsRequest{})
	require.NotNil(t, bifrostErr)
}

// oMLX accepts native sampling extensions (e.g. chat_template_kwargs, used to
// switch Qwen thinking off with enable_thinking:false) on the wire. The omlx
// provider turns extra-param passthrough on by itself: the caller does not set
// BifrostContextKeyPassthroughExtraParams, yet the fields still reach the
// backend, while the standard OpenAI fields convert as usual.
func TestOmlxChatCompletion_PassesChatTemplateKwargsThrough(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxChatResponseBody)
	}))
	defer server.Close()

	// The provider-level URL is a decoy: the key's omlx_key_config.url wins.
	decoy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request reached the provider-level base URL instead of the key's: %s", r.URL.Path)
	}))
	defer decoy.Close()
	provider := newTestOmlxProvider(t, decoy.URL+"/")

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{
		Models:        []string{"*"},
		OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(server.URL + "/")},
	}
	req := omlxUserChatRequest(schemas.Omlx, map[string]interface{}{
		"chat_template_kwargs": map[string]interface{}{"enable_thinking": false},
		"repetition_penalty":   1.05,
	})

	resp, bifrostErr := provider.ChatCompletion(ctx, key, req)
	require.Nil(t, bifrostErr)

	mu.Lock()
	body := string(gotBody)
	mu.Unlock()
	require.Contains(t, body, `"chat_template_kwargs":{"enable_thinking":false}`)
	require.Contains(t, body, `"repetition_penalty":1.05`)
	require.Contains(t, body, `"model":"Qwen/Qwen3-4B"`)

	require.Equal(t, "chatcmpl-test", resp.ID)
	require.Len(t, resp.Choices, 1)
	require.NotNil(t, resp.Choices[0].ChatNonStreamResponseChoice)
	require.NotNil(t, resp.Choices[0].Message.Content.ContentStr)
	require.Equal(t, "Hello!", *resp.Choices[0].Message.Content.ContentStr)
	require.NotNil(t, resp.Usage)
	require.Equal(t, 5, resp.Usage.PromptTokens)
	require.Equal(t, 8, resp.Usage.TotalTokens)
	require.Equal(t, "chat.completion", resp.Object)
}

// A keyless oMLX must not get an Authorization header; a key value is sent as a
// bearer token. This is the ollama/sgl local-server posture.
func TestOmlxChatAuthentication(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotAuth []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxChatResponseBody)
	}))
	defer server.Close()
	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	_, err := provider.ChatCompletion(ctx, omlxTestKey(server.URL), omlxUserChatRequest(schemas.Omlx, nil))
	require.Nil(t, err)
	_, err = provider.ChatCompletion(ctx, schemas.Key{Value: *schemas.NewSecretVar("omlx-token"), OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(server.URL)}}, omlxUserChatRequest(schemas.Omlx, nil))
	require.Nil(t, err)

	mu.Lock()
	auths := gotAuth
	mu.Unlock()
	require.Len(t, auths, 2)
	require.Empty(t, auths[0], "a keyless oMLX must not get an Authorization header")
	require.Equal(t, "Bearer omlx-token", auths[1])
}

// The same request run through the typed OpenAI converter without the
// passthrough flag loses chat_template_kwargs entirely — the silent drop that
// makes a plain openai-compat shim unsafe for oMLX-native sampling params.
// With the flag on, the converter path emits them again.
func TestOpenAIConverterDropsExtraParamsWithoutPassthrough(t *testing.T) {
	t.Parallel()
	extra := map[string]interface{}{
		"chat_template_kwargs": map[string]interface{}{"enable_thinking": false},
	}
	bifrostReq := omlxUserChatRequest(schemas.OpenAI, extra)

	withoutFlag := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	body, bifrostErr := providerUtils.CheckContextAndGetRequestBodyFromInterface(withoutFlag, bifrostReq,
		func() (providerUtils.RequestBodyWithExtraParams, error) {
			return openai.ToOpenAIChatRequest(withoutFlag, bifrostReq), nil
		})
	require.Nil(t, bifrostErr)
	var bare map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &bare))
	require.NotContains(t, bare, "chat_template_kwargs", "the typed converter must drop unmodeled fields without passthrough")

	withFlag := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	withFlag.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	body, bifrostErr = providerUtils.CheckContextAndGetRequestBodyFromInterface(withFlag, bifrostReq,
		func() (providerUtils.RequestBodyWithExtraParams, error) {
			return openai.ToOpenAIChatRequest(withFlag, bifrostReq), nil
		})
	require.Nil(t, bifrostErr)
	require.Contains(t, string(body), `"chat_template_kwargs":{"enable_thinking":false}`)
}

// Streaming is standard OpenAI SSE: the body carries the extra params (the
// provider forces passthrough for streams too), chunks parse, and [DONE] ends
// the stream.
func TestOmlxChatCompletionStream_PassesExtraParamsAndParsesSSE(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"chatcmpl-s","object":"chat.completion.chunk","created":1,"model":"Qwen/Qwen3-4B","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"},"finish_reason":null}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"chatcmpl-s","object":"chat.completion.chunk","created":1,"model":"Qwen/Qwen3-4B","choices":[{"index":0,"delta":{"content":"!"},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	req := omlxUserChatRequest(schemas.Omlx, map[string]interface{}{
		"chat_template_kwargs": map[string]interface{}{"enable_thinking": false},
	})

	stream, bifrostErr := provider.ChatCompletionStream(ctx, noopPostHookRunner, nil, omlxTestKey(server.URL), req)
	require.Nil(t, bifrostErr)
	require.NotNil(t, stream)

	var texts []string
	timeout := time.After(10 * time.Second)
recvLoop:
	for {
		select {
		case <-timeout:
			t.Fatal("stream did not finish")
			break recvLoop
		case chunk, ok := <-stream:
			if !ok {
				break recvLoop
			}
			if chunk == nil {
				continue
			}
			if chunk.BifrostError != nil {
				t.Fatalf("stream error: %v", chunk.BifrostError.Error.Message)
			}
			if chunk.BifrostChatResponse != nil {
				for _, choice := range chunk.BifrostChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						texts = append(texts, *choice.Delta.Content)
					}
				}
			}
		}
	}
	require.Equal(t, "Hello!", strings.Join(texts, ""))

	mu.Lock()
	body := string(gotBody)
	mu.Unlock()
	require.Contains(t, body, `"chat_template_kwargs":{"enable_thinking":false}`)
	require.Contains(t, body, `"stream":true`)
}

func noopPostHookRunner(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

// --- responses --------------------------------------------------------------

// omlxResponsesResponseBody is oMLX's real reply on /v1/responses: a native
// response object carrying a reasoning summary item and an assistant message.
const omlxResponsesResponseBody = `{
	"id": "resp_test",
	"object": "response",
	"created_at": 1796446820,
	"model": "Qwen/Qwen3-4B",
	"status": "completed",
	"output": [
		{"type": "reasoning", "id": "rs_test", "status": "completed", "summary": [{"type": "summary_text", "text": "greet"}]},
		{"type": "message", "id": "msg_test", "status": "completed", "role": "assistant", "content": [{"type": "output_text", "text": "Hello!", "annotations": []}]}
	],
	"usage": {"input_tokens": 5, "output_tokens": 3, "total_tokens": 8, "input_tokens_details": {"cached_tokens": 0}, "output_tokens_details": {"reasoning_tokens": 0}}
}`

func omlxResponsesRequest(extra map[string]interface{}) *schemas.BifrostResponsesRequest {
	params := &schemas.ResponsesParameters{}
	if extra != nil {
		params.ExtraParams = extra
	}
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Omlx,
		Model:    "Qwen/Qwen3-4B",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")},
		}},
		Params: params,
	}
}

// omlxResponsesStream is the SSE body oMLX emits for a streaming responses call:
// event/data frames ending on response.completed, with no [DONE] marker after it.
const omlxResponsesStream = "event: response.created\n" +
	`data: {"type":"response.created","sequence_number":1,"response":{"id":"resp_stream","object":"response","created_at":1,"model":"Qwen/Qwen3-4B","status":"in_progress"}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_stream","output_index":0,"content_index":0,"delta":"Hello"}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","sequence_number":3,"item_id":"msg_stream","output_index":0,"content_index":0,"delta":"!"}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_stream","object":"response","created_at":1,"model":"Qwen/Qwen3-4B","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}}` + "\n\n"

// oMLX serves the OpenAI Responses API natively, so a responses request goes to
// /v1/responses (not through chat) carrying the Responses-only fields —
// instructions, max_output_tokens, previous_response_id, store — that the chat
// conversion used to drop, and the reply is read as a real response object. The
// key's own omlx_key_config.url wins over the provider-level base URL.
func TestOmlxResponses_HitsNativeResponsesEndpoint(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotBody = r.URL.Path, body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxResponsesResponseBody)
	}))
	defer server.Close()

	decoy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request reached the provider-level base URL instead of the key's: %s", r.URL.Path)
	}))
	defer decoy.Close()

	provider := newTestOmlxProvider(t, decoy.URL+"/")
	key := schemas.Key{
		Models:        []string{"*"},
		OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(server.URL + "/")},
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	req := omlxResponsesRequest(nil)
	req.Params.Instructions = schemas.Ptr("be terse")
	req.Params.MaxOutputTokens = schemas.Ptr(20)
	req.Params.PreviousResponseID = schemas.Ptr("resp_prev")
	req.Params.Store = schemas.Ptr(true)

	resp, bifrostErr := provider.Responses(ctx, key, req)
	require.Nil(t, bifrostErr)

	mu.Lock()
	path, body := gotPath, string(gotBody)
	mu.Unlock()
	require.Equal(t, "/v1/responses", path)
	require.Contains(t, body, `"model":"Qwen/Qwen3-4B"`)
	require.Contains(t, body, `"instructions":"be terse"`)
	require.Contains(t, body, `"max_output_tokens":20`)
	require.Contains(t, body, `"previous_response_id":"resp_prev"`)
	require.Contains(t, body, `"store":true`)
	require.Contains(t, body, "Hello")
	require.NotContains(t, body, `"messages"`, "the Responses wire shape must be sent, not a chat body")

	require.NotNil(t, resp)
	require.Equal(t, "resp_test", *resp.ID)
	require.Equal(t, "response", resp.Object)
	require.Equal(t, "completed", *resp.Status)
	require.Len(t, resp.Output, 2)
	var text string
	for _, item := range resp.Output {
		if item.Content == nil {
			continue
		}
		for _, block := range item.Content.ContentBlocks {
			if block.Type == schemas.ResponsesOutputMessageContentTypeText && block.Text != nil {
				text = *block.Text
			}
		}
	}
	require.Equal(t, "Hello!", text)
	require.NotNil(t, resp.Usage)
	require.Equal(t, 5, resp.Usage.InputTokens)
	require.Equal(t, 3, resp.Usage.OutputTokens)
	require.Equal(t, 8, resp.Usage.TotalTokens)
}

// Responses gets the same forced passthrough as chat and text: an oMLX-native
// extension (oMLX models chat_template_kwargs on its own ResponsesRequest)
// reaches the wire although the caller did not set
// BifrostContextKeyPassthroughExtraParams.
func TestOmlxResponses_PassesExtraParamsThrough(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		require.Equal(t, "/v1/responses", r.URL.Path)
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, omlxResponsesStream)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxResponsesResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	extra := map[string]interface{}{
		"chat_template_kwargs": map[string]interface{}{"enable_thinking": false},
		"repetition_penalty":   1.05,
	}

	_, bifrostErr := provider.Responses(ctx, omlxTestKey(server.URL), omlxResponsesRequest(extra))
	require.Nil(t, bifrostErr)

	stream, bifrostErr := provider.ResponsesStream(ctx, noopPostHookRunner, nil, omlxTestKey(server.URL), omlxResponsesRequest(extra))
	require.Nil(t, bifrostErr)
	for chunk := range stream {
		if chunk != nil && chunk.BifrostError != nil {
			t.Fatalf("stream error: %v", chunk.BifrostError.Error.Message)
		}
	}

	mu.Lock()
	got := bodies
	mu.Unlock()
	require.Len(t, got, 2)
	for _, body := range got {
		require.Contains(t, body, `"chat_template_kwargs":{"enable_thinking":false}`)
		require.Contains(t, body, `"repetition_penalty":1.05`)
	}
	require.Contains(t, got[1], `"stream":true`)
	require.NotContains(t, got[0], `"stream"`)
}

// The streaming path reads oMLX's Responses SSE events as they are: deltas come
// through in order and response.completed closes the stream — oMLX does not send
// a [DONE] marker afterwards.
func TestOmlxResponsesStream_ParsesResponsesSSE(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath, gotAccept string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotAccept = r.URL.Path, r.Header.Get("Accept")
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, omlxResponsesStream)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	stream, bifrostErr := provider.ResponsesStream(ctx, noopPostHookRunner, nil, omlxTestKey(server.URL), omlxResponsesRequest(nil))
	require.Nil(t, bifrostErr)
	require.NotNil(t, stream)

	var deltas, types []string
	timeout := time.After(10 * time.Second)
recvLoop:
	for {
		select {
		case <-timeout:
			t.Fatal("stream did not finish")
			break recvLoop
		case chunk, ok := <-stream:
			if !ok {
				break recvLoop
			}
			if chunk == nil {
				continue
			}
			if chunk.BifrostError != nil {
				t.Fatalf("stream error: %v", chunk.BifrostError.Error.Message)
			}
			event := chunk.BifrostResponsesStreamResponse
			if event == nil {
				continue
			}
			types = append(types, string(event.Type))
			if event.Delta != nil {
				deltas = append(deltas, *event.Delta)
			}
		}
	}

	mu.Lock()
	path, accept := gotPath, gotAccept
	mu.Unlock()
	require.Equal(t, "/v1/responses", path)
	require.Equal(t, "text/event-stream", accept)
	require.Equal(t, "Hello!", strings.Join(deltas, ""))
	require.Equal(t, "response.created", types[0])
	require.Equal(t, "response.completed", types[len(types)-1],
		"the terminal event must close the stream without a [DONE] marker")
}

// oMLX answers /v1/responses errors in the OpenAI shape, so status and message
// reach the caller unchanged — on the unary path and on the streaming path, where
// a non-200 before the first byte is returned as an error rather than a chunk.
// With no key URL configured both fail locally, without dialing.
func TestOmlxResponses_PassesOmlxErrorsThrough(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = fmt.Fprint(w, `{"error":{"message":"body -> input: Field required","type":"invalid_request_error","param":"input","code":null}}`)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	_, bifrostErr := provider.Responses(ctx, omlxTestKey(server.URL), omlxResponsesRequest(nil))
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusUnprocessableEntity), bifrostErr.StatusCode)
	require.NotNil(t, bifrostErr.Error)
	require.Equal(t, "body -> input: Field required", bifrostErr.Error.Message)

	_, bifrostErr = provider.ResponsesStream(ctx, noopPostHookRunner, nil, omlxTestKey(server.URL), omlxResponsesRequest(nil))
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusUnprocessableEntity), bifrostErr.StatusCode)
	require.Equal(t, "body -> input: Field required", bifrostErr.Error.Message)

	noURL := newTestOmlxProvider(t, "")
	_, bifrostErr = noURL.Responses(ctx, schemas.Key{}, omlxResponsesRequest(nil))
	require.NotNil(t, bifrostErr)
	require.Contains(t, bifrostErr.Error.Message, "no server URL configured")

	_, bifrostErr = noURL.ResponsesStream(ctx, noopPostHookRunner, nil, schemas.Key{}, omlxResponsesRequest(nil))
	require.NotNil(t, bifrostErr)
	require.Contains(t, bifrostErr.Error.Message, "no server URL configured")
}

// Embedding reaches oMLX's OpenAI-compatible /v1/embeddings.
func TestOmlxEmbedding(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"object":"list","model":"qwen3-embedding","data":[{"object":"embedding","index":0,"embedding":[0.25,0.5]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	text := "hello"
	resp, bifrostErr := provider.Embedding(ctx, omlxTestKey(server.URL), &schemas.BifrostEmbeddingRequest{
		Provider: schemas.Omlx,
		Model:    "qwen3-embedding",
		Input:    []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &text}}}},
	})
	require.Nil(t, bifrostErr)
	require.Len(t, resp.Data, 1)

	mu.Lock()
	path := gotPath
	mu.Unlock()
	require.Equal(t, "/v1/embeddings", path)
}

// List models fans out per key, so every oMLX server answers for its own URL;
// results come back under the omlx/ prefix.
func TestOmlxListModels_QueriesEachKeysURL(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var paths []string
	modelServer := func(id string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"object":"list","data":[{"id":%q,"object":"model","created":1727740800,"owned_by":"omlx"}]}`, id)
		}))
	}
	serverA := modelServer("Qwen/Qwen3-4B")
	defer serverA.Close()
	serverB := modelServer("gpt-oss-20b")
	defer serverB.Close()

	// Provider-level URL must not be used when every key carries its own.
	provider := newTestOmlxProvider(t, "http://127.0.0.1:1")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	keys := []schemas.Key{
		{Models: []string{"*"}, OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(serverA.URL)}},
		{Models: []string{"*"}, OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(serverB.URL)}},
	}
	resp, bifrostErr := provider.ListModels(ctx, keys, &schemas.BifrostListModelsRequest{
		Provider: schemas.Omlx,
	})
	require.Nil(t, bifrostErr)
	require.Len(t, resp.Data, 2)

	ids := make([]string, 0, len(resp.Data))
	for _, m := range resp.Data {
		ids = append(ids, m.ID)
	}
	require.Contains(t, ids, "omlx/Qwen/Qwen3-4B")
	require.Contains(t, ids, "omlx/gpt-oss-20b")

	mu.Lock()
	got := paths
	mu.Unlock()
	require.ElementsMatch(t, []string{"/v1/models", "/v1/models"}, got)
}

// A retrieve must use the key's own oMLX URL over the provider-level one,
// accept namespaced HF-style ids ("Qwen/Qwen3-4B") by escaping each path
// segment, and refuse dot-segment ids that could reshape the URL.
func TestOmlxModelRetrieve(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var gotPath string
	keyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath = r.URL.Path
		mu.Unlock()
		id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
		_, _ = fmt.Fprintf(w, `{"id":%q,"object":"model","created":1727740800,"owned_by":"omlx"}`, id)
	}))
	defer keyServer.Close()
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request reached the provider-level base URL instead of the key's: %s", r.URL.Path)
	}))
	defer providerServer.Close()

	provider := newTestOmlxProvider(t, providerServer.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(keyServer.URL)}}

	response, bifrostErr := provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "gpt-oss-20b"})
	require.Nil(t, bifrostErr)

	mu.Lock()
	path := gotPath
	mu.Unlock()
	require.Equal(t, "/v1/models/gpt-oss-20b", path)
	require.Equal(t, "omlx/gpt-oss-20b", response.ID)
	require.Equal(t, schemas.Ptr("omlx"), response.OwnedBy)

	// HF-style ids contain '/': each segment must be escaped and the slash
	// kept as a path separator, not rejected with a 400.
	response, bifrostErr = provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "Qwen/Qwen3-4B"})
	require.Nil(t, bifrostErr)

	mu.Lock()
	path = gotPath
	mu.Unlock()
	require.Equal(t, "/v1/models/Qwen/Qwen3-4B", path)
	require.Equal(t, "omlx/Qwen/Qwen3-4B", response.ID)

	_, bifrostErr = provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "../api/tags"})
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusBadRequest), bifrostErr.StatusCode)
}

// --- decisions -------------------------------------------------------------

const omlxDecisionResponseBody = `{"model":"nimble","answers":{"is_red":{"type":"noul","noul":0.91}},"usage":{"input_tokens":42,"output_tokens":0}}`

func newOmlxDecisionRequest(input schemas.DecisionInput) *schemas.BifrostDecisionRequest {
	return &schemas.BifrostDecisionRequest{
		Provider: schemas.Omlx,
		Model:    "nimble",
		Input:    input,
		Questions: []schemas.DecisionQuestion{
			{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("is_red"), Instructions: schemas.NewDecisionText("Is the image mostly red?")},
		},
	}
}

// A decision posts Typesafe's systemone body to the key's oMLX URL at
// /v1/systemone, sends Bearer auth only when the key has a value, and maps
// oMLX's answers and usage back to Bifrost.
func TestOmlxDecision_PostsSystemOneBody(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath, gotAuth string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotAuth, gotBody = r.URL.Path, r.Header.Get("Authorization"), body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxDecisionResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := newOmlxDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")})

	resp, bifrostErr := provider.Decision(ctx, omlxTestKey(server.URL), request)
	require.Nil(t, bifrostErr)

	mu.Lock()
	path, auth, body := gotPath, gotAuth, gotBody
	mu.Unlock()
	require.Equal(t, "/v1/systemone", path)
	require.Empty(t, auth, "a keyless oMLX must not get an Authorization header")

	want, err := typesafe.ToTypesafeDecisionRequest(request)
	require.NoError(t, err)
	wantBody, err := providerUtils.MarshalProviderRequest(want)
	require.NoError(t, err)
	require.JSONEq(t, string(wantBody), string(body), "the wire body must be exactly Typesafe's systemone shape")

	require.Len(t, resp.Answers, 1)
	require.NotNil(t, resp.Answers[0].Probability)
	require.Equal(t, 0.91, *resp.Answers[0].Probability)
	require.NotNil(t, resp.Usage)
	require.Equal(t, 42, resp.Usage.PromptTokens)

	keyWithValue := schemas.Key{Value: *schemas.NewSecretVar("omlx-token"), OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(server.URL)}}
	_, bifrostErr = provider.Decision(ctx, keyWithValue, newOmlxDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")}))
	require.Nil(t, bifrostErr)
	mu.Lock()
	auth = gotAuth
	mu.Unlock()
	require.Equal(t, "Bearer omlx-token", auth)
}

// An inline image part (sent without an ID) is oMLX visual evidence: it leaves
// the state and travels in the top-level images field, oMLX's extension to the
// systemone shape. Text that stays in the input keeps the state it renders to.
func TestOmlxDecision_InlineImagesBecomeImagesField(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxDecisionResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	textAndImage := newOmlxDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{
		Role: "user",
		Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("what color?")},
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,AAAA")},
		}},
	}}})
	_, bifrostErr := provider.Decision(ctx, omlxTestKey(server.URL), textAndImage)
	require.Nil(t, bifrostErr)
	require.Len(t, textAndImage.Input.Messages[0].Content.Parts, 2, "the conversion must not mutate the caller's input")

	imagesOnly := newOmlxDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{
		Role: "user",
		Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,BBBB")},
		}},
	}}})
	_, bifrostErr = provider.Decision(ctx, omlxTestKey(server.URL), imagesOnly)
	require.Nil(t, bifrostErr)

	mu.Lock()
	got := bodies
	mu.Unlock()
	require.Len(t, got, 2)

	var withText map[string]interface{}
	require.NoError(t, json.Unmarshal(got[0], &withText))
	require.Equal(t, []interface{}{"data:image/png;base64,AAAA"}, withText["images"], "the inline image URL goes to the images field")
	stateJSON, err := json.Marshal(withText["state"])
	require.NoError(t, err)
	require.Contains(t, string(stateJSON), "what color?", "the text part stays in the state")
	require.NotContains(t, string(stateJSON), "input_image", "the image part leaves the state")

	var withoutText map[string]interface{}
	require.NoError(t, json.Unmarshal(got[1], &withoutText))
	require.Equal(t, "(see image)", withoutText["state"], "an images-only input gets oMLX's image placeholder state")
	require.Equal(t, []interface{}{"data:image/png;base64,BBBB"}, withoutText["images"])
}

// A tool-output message carries its evidence in the tool fields and can arrive
// with a non-nil but empty content-parts list. Once another message contributes
// inline images, such a message — and its nil-parts sibling — must stay in the
// state with its output, not be dropped as an emptied message.
func TestOmlxDecision_InlineImageLiftingKeepsToolOutputEvidence(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxDecisionResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	toolOutput := func(parts []schemas.DecisionInputPart) schemas.DecisionInputMessage {
		return schemas.DecisionInputMessage{
			Type:    schemas.Ptr("function_call_output"),
			CallID:  schemas.Ptr("call_1"),
			Output:  &schemas.DecisionInputContent{Text: schemas.Ptr("the sky is blue")},
			Content: schemas.DecisionInputContent{Parts: parts},
		}
	}
	textAndImage := []schemas.DecisionInputMessage{
		{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("what color?")},
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,CCCC")},
		}}},
		toolOutput([]schemas.DecisionInputPart{}),
	}
	imagesOnly := []schemas.DecisionInputMessage{
		{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,DDDD")},
		}}},
		toolOutput([]schemas.DecisionInputPart{}),
	}
	emptyParts := []schemas.DecisionInputMessage{
		{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,EEEE")},
		}}},
		toolOutput(nil),
	}

	requests := []*schemas.BifrostDecisionRequest{}
	for _, messages := range [][]schemas.DecisionInputMessage{textAndImage, imagesOnly, emptyParts} {
		requests = append(requests, newOmlxDecisionRequest(schemas.DecisionInput{Messages: messages}))
	}
	for _, request := range requests {
		_, bifrostErr := provider.Decision(ctx, omlxTestKey(server.URL), request)
		require.Nil(t, bifrostErr)
		require.Len(t, request.Input.Messages[1].Content.Parts, len(textAndImage[1].Content.Parts), "the conversion must not mutate the caller's tool message")
	}

	mu.Lock()
	got := bodies
	mu.Unlock()
	require.Len(t, got, 3)
	for i, body := range got {
		var decoded map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &decoded))
		require.NotEmpty(t, decoded["images"], "case %d: the inline image is lifted to the images field", i)
		stateJSON, err := json.Marshal(decoded["state"])
		require.NoError(t, err)
		require.Contains(t, string(stateJSON), "call_1", "case %d: the tool-output message stays in the state", i)
		require.Contains(t, string(stateJSON), "the sky is blue", "case %d: the tool output reaches the model", i)
		require.NotContains(t, string(stateJSON), "input_image", "case %d: inline image parts leave the state", i)
	}
	require.Equal(t, []interface{}{"data:image/png;base64,CCCC"}, func() []interface{} {
		var d map[string]interface{}
		_ = json.Unmarshal(got[0], &d)
		return d["images"].([]interface{})
	}())
}

// Tool evidence means the tool item types and the tool payload fields, nothing
// else: a plain message that happens to carry type "message" or "reasoning", or
// a Name, is not tool evidence, so an image-only one collapses when its parts
// are lifted and the input reads as images-only. A message declaring a tool
// item type, or carrying CallID or Output, stays with its parts emptied.
func TestOmlxDecision_ToolEvidenceLimitedToToolItems(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxDecisionResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	imageOnly := func(url string, decorate func(m *schemas.DecisionInputMessage)) schemas.DecisionInputMessage {
		message := schemas.DecisionInputMessage{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr(url)},
		}}}
		decorate(&message)
		return message
	}
	cases := []struct {
		name        string
		message     schemas.DecisionInputMessage
		wantState   string // "" = the state must be a message array, not the placeholder
		wantInState string // for kept messages
	}{
		{"typed plain message is not tool evidence",
			imageOnly("data:image/png;base64,FFFF", func(m *schemas.DecisionInputMessage) {
				m.Type = schemas.Ptr(schemas.DecisionInputItemTypeMessage)
			}), "(see image)", ""},
		{"typed reasoning message is not tool evidence",
			imageOnly("data:image/png;base64,GGGG", func(m *schemas.DecisionInputMessage) {
				m.Type = schemas.Ptr("reasoning")
			}), "(see image)", ""},
		{"a name alone is not tool evidence",
			imageOnly("data:image/png;base64,HHHH", func(m *schemas.DecisionInputMessage) {
				m.Name = schemas.Ptr("writer")
			}), "(see image)", ""},
		{"a function_call item stays",
			imageOnly("data:image/png;base64,IIII", func(m *schemas.DecisionInputMessage) {
				m.Type = schemas.Ptr(schemas.DecisionInputItemTypeFunctionCall)
				m.ID = schemas.Ptr("item_1")
				m.Name = schemas.Ptr("lookup")
				m.Arguments = schemas.Ptr("{}")
			}), "", "item_1"},
		{"a custom_tool_call_output item stays",
			imageOnly("data:image/png;base64,JJJJ", func(m *schemas.DecisionInputMessage) {
				m.Type = schemas.Ptr(schemas.DecisionInputItemTypeCustomToolCallOutput)
				m.CallID = schemas.Ptr("call_9")
				m.Output = &schemas.DecisionInputContent{Text: schemas.Ptr("four pixels")}
			}), "", "call_9"},
	}

	for _, tc := range cases {
		request := newOmlxDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{tc.message}})
		_, bifrostErr := provider.Decision(ctx, omlxTestKey(server.URL), request)
		require.Nil(t, bifrostErr, tc.name)
		require.Len(t, request.Input.Messages[0].Content.Parts, 1, "%s: the conversion must not mutate the caller's input", tc.name)

		mu.Lock()
		body := bodies[len(bodies)-1]
		mu.Unlock()
		var decoded map[string]interface{}
		require.NoError(t, json.Unmarshal(body, &decoded))
		require.Equal(t, []interface{}{*tc.message.Content.Parts[0].ImageURL}, decoded["images"], tc.name+": the inline image URL goes to the images field")
		if tc.wantState != "" {
			require.Equal(t, tc.wantState, decoded["state"], tc.name+": an image-only plain message collapses to the placeholder state")
			continue
		}
		stateJSON, err := json.Marshal(decoded["state"])
		require.NoError(t, err)
		require.Contains(t, string(stateJSON), tc.wantInState, tc.name+": the tool item stays in the state")
		require.NotContains(t, string(stateJSON), "input_image", tc.name+": its lifted image leaves the state")
	}
}

// An image part sent under an ID is a Typesafe asset, not an inline image: it
// keeps the assets shape through this provider and adds no images field.
func TestOmlxDecision_AssetPartsKeepTypesafeShape(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxDecisionResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	request := newOmlxDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{
		Role: "user",
		Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("what color?")},
			{Type: schemas.DecisionInputPartTypeImage, ID: schemas.Ptr("img1"), Data: schemas.DecisionData{File: png}},
		}},
	}}})
	_, bifrostErr := provider.Decision(ctx, omlxTestKey(server.URL), request)
	require.Nil(t, bifrostErr)

	mu.Lock()
	body := bodies[0]
	mu.Unlock()
	var decoded map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &decoded))
	require.NotContains(t, decoded, "images", "an asset part is not an inline image")
	require.Equal(t, "what color?", decoded["state"], "the asset's message flattens to its text state")
	assets, ok := decoded["assets"].(map[string]interface{})
	require.True(t, ok, "the asset part lands in the assets map")
	asset, ok := assets["img1"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "image", asset["type"])
	require.Equal(t, "png", asset["format"])
	require.Equal(t, base64.StdEncoding.EncodeToString(png), asset["data_base64"])
}

// Unlike chat, decisions do not force passthrough on: oMLX-native extra params
// (a chat_template_kwargs the systemone route might want) reach the wire only
// when the caller asks, and are otherwise dropped like any unmodeled field.
func TestOmlxDecision_ExtraParamsRequirePassthrough(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxDecisionResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	extra := map[string]interface{}{"chat_template_kwargs": map[string]interface{}{"enable_thinking": false}}

	plain := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := newOmlxDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")})
	request.ExtraParams = extra
	_, bifrostErr := provider.Decision(plain, omlxTestKey(server.URL), request)
	require.Nil(t, bifrostErr)

	opted := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	opted.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	request = newOmlxDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")})
	request.ExtraParams = extra
	_, bifrostErr = provider.Decision(opted, omlxTestKey(server.URL), request)
	require.Nil(t, bifrostErr)

	mu.Lock()
	got := bodies
	mu.Unlock()
	require.Len(t, got, 2)
	require.NotContains(t, got[0], "chat_template_kwargs")
	require.Contains(t, got[1], `"chat_template_kwargs":{"enable_thinking":false}`)
}

// oMLX's own errors reach the caller with their status and message, in both
// its native {"error":"..."} string shape (read via gjson, since the OpenAI
// parser cannot decode it) and the OpenAI-shaped one.
func TestOmlxDecision_PassesOmlxErrorsThrough(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"native not pulled":  {status: http.StatusNotFound, body: `{"error":"model 'nimble' not found"}`, want: "model 'nimble' not found"},
		"native bad request": {status: http.StatusBadRequest, body: `{"error":"state must be a string, object, or array"}`, want: "state must be a string, object, or array"},
		"openai shaped":      {status: http.StatusBadRequest, body: `{"error":{"message":"model does not support decisions","type":"invalid_request_error"}}`, want: "model does not support decisions"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprint(w, tc.body)
		}))
		provider := newTestOmlxProvider(t, server.URL)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		_, bifrostErr := provider.Decision(ctx, omlxTestKey(server.URL), newOmlxDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")}))
		server.Close()
		require.NotNil(t, bifrostErr, name)
		require.Equal(t, schemas.Ptr(tc.status), bifrostErr.StatusCode, name)
		require.NotNil(t, bifrostErr.Error, name)
		require.Equal(t, tc.want, bifrostErr.Error.Message, name)
	}
}

// --- rerank ----------------------------------------------------------------

const omlxRerankResponseBody = `{"id":"rerank-test","model":"mixedbread-ai/mxbai-rerank-xsmall-v1","results":[{"index":2,"relevance_score":0.9},{"index":0,"relevance_score":0.4,"document":{"content":"doc zero"}},{"index":1,"relevance_score":0.1}],"usage":{"total_tokens":128}}`

func newOmlxRerankRequest() *schemas.BifrostRerankRequest {
	return &schemas.BifrostRerankRequest{
		Provider:  schemas.Omlx,
		Model:     "mixedbread-ai/mxbai-rerank-xsmall-v1",
		Query:     "what is omlx?",
		Documents: []schemas.RerankDocument{{Text: "doc zero"}, {Text: "doc one"}, {Text: "doc two"}},
		Params: &schemas.RerankParameters{
			TopN:            schemas.Ptr(3),
			MaxTokensPerDoc: schemas.Ptr(512),
			ReturnDocuments: schemas.Ptr(true),
		},
	}
}

// A rerank posts oMLX's native /v1/rerank body — documents flattened to plain
// strings, max_tokens_per_doc translated to oMLX's max_length, top_n and
// return_documents as modeled params — to the key's URL, sends Bearer auth
// only when the key has a value, and maps oMLX's Cohere/Jina-shaped reply
// (including total_tokens-only usage) back to Bifrost, with documents attached
// in request order when return_documents is on.
func TestOmlxRerank_PostsNativeBody(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath, gotAuth string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotAuth, gotBody = r.URL.Path, r.Header.Get("Authorization"), body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxRerankResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	resp, bifrostErr := provider.Rerank(ctx, omlxTestKey(server.URL), newOmlxRerankRequest())
	require.Nil(t, bifrostErr)

	mu.Lock()
	path, auth, body := gotPath, gotAuth, gotBody
	mu.Unlock()
	require.Equal(t, "/v1/rerank", path)
	require.Empty(t, auth, "a keyless oMLX must not get an Authorization header")
	require.JSONEq(t, `{"model":"mixedbread-ai/mxbai-rerank-xsmall-v1","query":"what is omlx?","documents":["doc zero","doc one","doc two"],"top_n":3,"max_length":512,"return_documents":true}`, string(body))

	require.Equal(t, "rerank-test", resp.ID)
	require.Equal(t, "mixedbread-ai/mxbai-rerank-xsmall-v1", resp.Model)
	require.NotNil(t, resp.Usage)
	require.Equal(t, 128, resp.Usage.TotalTokens)
	// Results come back ordered by relevance, documents resolved from the
	// request by index.
	require.Len(t, resp.Results, 3)
	require.Equal(t, 2, resp.Results[0].Index)
	require.Equal(t, 0.9, resp.Results[0].RelevanceScore)
	require.NotNil(t, resp.Results[0].Document)
	require.Equal(t, "doc two", resp.Results[0].Document.Text)
	require.Equal(t, 0, resp.Results[1].Index)
	require.NotNil(t, resp.Results[1].Document)
	require.Equal(t, "doc zero", resp.Results[1].Document.Text)

	keyWithValue := schemas.Key{Value: *schemas.NewSecretVar("omlx-token"), OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(server.URL)}}
	_, bifrostErr = provider.Rerank(ctx, keyWithValue, newOmlxRerankRequest())
	require.Nil(t, bifrostErr)
	mu.Lock()
	auth = gotAuth
	mu.Unlock()
	require.Equal(t, "Bearer omlx-token", auth)
}

// oMLX-only rerank fields (instruction, max_chunks_per_doc) have no Bifrost
// model counterpart and reach the wire through extra_params only when the
// caller opts into passthrough — same posture as decisions, unlike chat.
func TestOmlxRerank_ExtraParamsRequirePassthrough(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxRerankResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	extra := map[string]interface{}{"instruction": "Rank by relevance.", "max_chunks_per_doc": 2}

	plain := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := newOmlxRerankRequest()
	request.Params.ExtraParams = extra
	_, bifrostErr := provider.Rerank(plain, omlxTestKey(server.URL), request)
	require.Nil(t, bifrostErr)

	opted := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	opted.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	request = newOmlxRerankRequest()
	request.Params.ExtraParams = extra
	_, bifrostErr = provider.Rerank(opted, omlxTestKey(server.URL), request)
	require.Nil(t, bifrostErr)

	mu.Lock()
	got := bodies
	mu.Unlock()
	require.Len(t, got, 2)
	require.NotContains(t, got[0], "instruction")
	require.NotContains(t, got[0], "max_chunks_per_doc")
	require.Contains(t, got[1], `"instruction":"Rank by relevance."`)
	require.Contains(t, got[1], `"max_chunks_per_doc":2`)
}

// oMLX's own rerank errors reach the caller with their status and message, in
// both its native {"error":"..."} string shape and the OpenAI-shaped one.
func TestOmlxRerank_PassesOmlxErrorsThrough(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"native not served": {status: http.StatusBadRequest, body: `{"error":"model 'Qwen/Qwen3-4B' is not a reranker"}`, want: "model 'Qwen/Qwen3-4B' is not a reranker"},
		"openai shaped":     {status: http.StatusNotFound, body: `{"error":{"message":"model not loaded","type":"invalid_request_error"}}`, want: "model not loaded"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprint(w, tc.body)
		}))
		provider := newTestOmlxProvider(t, server.URL)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		_, bifrostErr := provider.Rerank(ctx, omlxTestKey(server.URL), newOmlxRerankRequest())
		server.Close()
		require.NotNil(t, bifrostErr, name)
		require.Equal(t, schemas.Ptr(tc.status), bifrostErr.StatusCode, name)
		require.NotNil(t, bifrostErr.Error, name)
		require.Equal(t, tc.want, bifrostErr.Error.Message, name)
	}
}

// --- count tokens ----------------------------------------------------------

const omlxCountTokensResponseBody = `{"input_tokens":42}`

// A Responses-shaped count-tokens request carrying a system prompt, a user turn,
// sampling params, and one function tool.
func newOmlxCountTokensRequest() *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Omlx,
		Model:    "Qwen/Qwen3-4B",
		Input: []schemas.ResponsesMessage{
			{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("You are terse.")}},
			{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")}},
		},
		Params: &schemas.ResponsesParameters{
			MaxOutputTokens: schemas.Ptr(512),
			Temperature:     schemas.Ptr(0.7),
			Tools: []schemas.ResponsesTool{{
				Type:        schemas.ResponsesToolTypeFunction,
				Name:        schemas.Ptr("get_weather"),
				Description: schemas.Ptr("Get the weather for a city."),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{
					Parameters: &schemas.ToolFunctionParameters{
						Type:       "object",
						Properties: schemas.NewOrderedMapFromPairs(schemas.KV("city", map[string]interface{}{"type": "string"})),
						Required:   []string{"city"},
					},
				},
			}},
		},
	}
}

// oMLX's only token counter is its Anthropic-compatible route: the request lands
// on /v1/messages/count_tokens with an Anthropic Messages body (system hoisted to
// the top level, tools kept) minus max_tokens/temperature, which that endpoint
// rejects, and {"input_tokens": N} maps onto Bifrost's count-tokens response.
func TestOmlxCountTokens_PostsAnthropicBodyToCountTokensRoute(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath, gotMethod string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotMethod, gotBody = r.URL.Path, r.Method, body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxCountTokensResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, bifrostErr := provider.CountTokens(ctx, omlxTestKey(server.URL), newOmlxCountTokensRequest())
	require.Nil(t, bifrostErr)

	mu.Lock()
	path, method, body := gotPath, gotMethod, string(gotBody)
	mu.Unlock()
	require.Equal(t, "/v1/messages/count_tokens", path)
	require.Equal(t, http.MethodPost, method)

	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &wire))
	require.Contains(t, wire, "model")
	require.Contains(t, wire, "messages")
	require.Contains(t, wire, "system", "the leading system message must be Anthropic's top-level system field")
	require.Contains(t, wire, "tools")
	require.Contains(t, string(wire["tools"]), "get_weather")
	require.NotContains(t, wire, "max_tokens", "count_tokens rejects max_tokens")
	require.NotContains(t, wire, "temperature", "count_tokens rejects temperature")

	require.NotNil(t, resp)
	require.Equal(t, 42, resp.InputTokens)
	require.NotNil(t, resp.TotalTokens)
	require.Equal(t, 42, *resp.TotalTokens)
	require.Equal(t, "Qwen/Qwen3-4B", resp.Model)
}

// Count tokens follows the provider's keyless posture: a local server with no key
// value gets no Authorization header, a key value is sent as a bearer token.
func TestOmlxCountTokensAuthentication(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotAuth []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, omlxCountTokensResponseBody)
	}))
	defer server.Close()

	provider := newTestOmlxProvider(t, server.URL)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	_, bifrostErr := provider.CountTokens(ctx, omlxTestKey(server.URL), newOmlxCountTokensRequest())
	require.Nil(t, bifrostErr)
	_, bifrostErr = provider.CountTokens(ctx, schemas.Key{Value: *schemas.NewSecretVar("omlx-token"), OmlxKeyConfig: &schemas.OmlxKeyConfig{URL: *schemas.NewSecretVar(server.URL)}}, newOmlxCountTokensRequest())
	require.Nil(t, bifrostErr)

	mu.Lock()
	auths := gotAuth
	mu.Unlock()
	require.Len(t, auths, 2)
	require.Empty(t, auths[0], "a keyless oMLX must not get an Authorization header")
	require.Equal(t, "Bearer omlx-token", auths[1])
}

// oMLX's own failures on the count-tokens route reach the caller with their status
// and message — both the Anthropic error envelope the route answers with and
// FastAPI's plain {"detail": "..."}.
func TestOmlxCountTokens_SurfacesErrors(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"anthropic envelope": {status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"model not found"}}`, want: "model not found"},
		"fastapi detail":     {status: http.StatusNotFound, body: `{"detail":"model 'Qwen/Qwen3-4B' is not loaded"}`, want: "model 'Qwen/Qwen3-4B' is not loaded"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprint(w, tc.body)
		}))
		provider := newTestOmlxProvider(t, server.URL)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		_, bifrostErr := provider.CountTokens(ctx, omlxTestKey(server.URL), newOmlxCountTokensRequest())
		server.Close()
		require.NotNil(t, bifrostErr, name)
		require.Equal(t, schemas.Ptr(tc.status), bifrostErr.StatusCode, name)
		require.NotNil(t, bifrostErr.Error, name)
		require.Contains(t, bifrostErr.Error.Message, tc.want, name)
	}
}

// With no key URL and no provider base URL, count tokens fails locally with the
// provider's configuration error instead of dialing an empty host.
func TestOmlxCountTokensMissingBaseURLFailsBeforeNetwork(t *testing.T) {
	t.Parallel()
	provider := newTestOmlxProvider(t, "")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bifrostErr := provider.CountTokens(ctx, schemas.Key{}, newOmlxCountTokensRequest())
	require.NotNil(t, bifrostErr)
	require.Contains(t, bifrostErr.Error.Message, "no server URL configured")
}

// --- unsupported surface ----------------------------------------------------

// Everything oMLX does not offer — OCR, image, video, batch, files,
// containers, cached contents (Google-only; delegating to
// openai would dial api.openai.com), and passthrough — fails fast with the
// standard unsupported-operation error instead of hitting the network.
func TestOmlxUnsupportedOperations(t *testing.T) {
	t.Parallel()
	provider := newTestOmlxProvider(t, "http://127.0.0.1:1")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{}
	keys := []schemas.Key{{}}
	finalizer := func(context.Context) {}

	cases := []struct {
		name string
		call func() *schemas.BifrostError
	}{
		{"OCR", func() *schemas.BifrostError { _, e := provider.OCR(ctx, key, &schemas.BifrostOCRRequest{}); return e }},
		{"SpeechStream", func() *schemas.BifrostError {
			_, e := provider.SpeechStream(ctx, noopPostHookRunner, finalizer, key, &schemas.BifrostSpeechRequest{})
			return e
		}},
		{"TranscriptionStream", func() *schemas.BifrostError {
			_, e := provider.TranscriptionStream(ctx, noopPostHookRunner, finalizer, key, &schemas.BifrostTranscriptionRequest{})
			return e
		}},
		{"ImageGeneration", func() *schemas.BifrostError {
			_, e := provider.ImageGeneration(ctx, key, &schemas.BifrostImageGenerationRequest{})
			return e
		}},
		{"ImageGenerationStream", func() *schemas.BifrostError {
			_, e := provider.ImageGenerationStream(ctx, noopPostHookRunner, finalizer, key, &schemas.BifrostImageGenerationRequest{})
			return e
		}},
		{"ImageEdit", func() *schemas.BifrostError {
			_, e := provider.ImageEdit(ctx, key, &schemas.BifrostImageEditRequest{})
			return e
		}},
		{"ImageEditStream", func() *schemas.BifrostError {
			_, e := provider.ImageEditStream(ctx, noopPostHookRunner, finalizer, key, &schemas.BifrostImageEditRequest{})
			return e
		}},
		{"ImageVariation", func() *schemas.BifrostError {
			_, e := provider.ImageVariation(ctx, key, &schemas.BifrostImageVariationRequest{})
			return e
		}},
		{"VideoGeneration", func() *schemas.BifrostError {
			_, e := provider.VideoGeneration(ctx, key, &schemas.BifrostVideoGenerationRequest{})
			return e
		}},
		{"VideoRetrieve", func() *schemas.BifrostError {
			_, e := provider.VideoRetrieve(ctx, key, &schemas.BifrostVideoRetrieveRequest{})
			return e
		}},
		{"VideoDownload", func() *schemas.BifrostError {
			_, e := provider.VideoDownload(ctx, key, &schemas.BifrostVideoDownloadRequest{})
			return e
		}},
		{"VideoDelete", func() *schemas.BifrostError {
			_, e := provider.VideoDelete(ctx, key, &schemas.BifrostVideoDeleteRequest{})
			return e
		}},
		{"VideoList", func() *schemas.BifrostError {
			_, e := provider.VideoList(ctx, key, &schemas.BifrostVideoListRequest{})
			return e
		}},
		{"VideoEdit", func() *schemas.BifrostError {
			_, e := provider.VideoEdit(ctx, key, &schemas.BifrostVideoEditRequest{})
			return e
		}},
		{"VideoRemix", func() *schemas.BifrostError {
			_, e := provider.VideoRemix(ctx, key, &schemas.BifrostVideoRemixRequest{})
			return e
		}},
		{"BatchCreate", func() *schemas.BifrostError {
			_, e := provider.BatchCreate(ctx, key, &schemas.BifrostBatchCreateRequest{})
			return e
		}},
		{"BatchList", func() *schemas.BifrostError {
			_, e := provider.BatchList(ctx, keys, &schemas.BifrostBatchListRequest{})
			return e
		}},
		{"BatchRetrieve", func() *schemas.BifrostError {
			_, e := provider.BatchRetrieve(ctx, keys, &schemas.BifrostBatchRetrieveRequest{})
			return e
		}},
		{"BatchCancel", func() *schemas.BifrostError {
			_, e := provider.BatchCancel(ctx, keys, &schemas.BifrostBatchCancelRequest{})
			return e
		}},
		{"BatchDelete", func() *schemas.BifrostError {
			_, e := provider.BatchDelete(ctx, keys, &schemas.BifrostBatchDeleteRequest{})
			return e
		}},
		{"BatchResults", func() *schemas.BifrostError {
			_, e := provider.BatchResults(ctx, keys, &schemas.BifrostBatchResultsRequest{})
			return e
		}},
		{"FileUpload", func() *schemas.BifrostError {
			_, e := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{})
			return e
		}},
		{"FileList", func() *schemas.BifrostError {
			_, e := provider.FileList(ctx, keys, &schemas.BifrostFileListRequest{})
			return e
		}},
		{"FileRetrieve", func() *schemas.BifrostError {
			_, e := provider.FileRetrieve(ctx, keys, &schemas.BifrostFileRetrieveRequest{})
			return e
		}},
		{"FileDelete", func() *schemas.BifrostError {
			_, e := provider.FileDelete(ctx, keys, &schemas.BifrostFileDeleteRequest{})
			return e
		}},
		{"FileContent", func() *schemas.BifrostError {
			_, e := provider.FileContent(ctx, keys, &schemas.BifrostFileContentRequest{})
			return e
		}},
		{"Compaction", func() *schemas.BifrostError {
			_, e := provider.Compaction(ctx, key, &schemas.BifrostCompactionRequest{})
			return e
		}},
		{"ContainerCreate", func() *schemas.BifrostError {
			_, e := provider.ContainerCreate(ctx, key, &schemas.BifrostContainerCreateRequest{})
			return e
		}},
		{"ContainerList", func() *schemas.BifrostError {
			_, e := provider.ContainerList(ctx, keys, &schemas.BifrostContainerListRequest{})
			return e
		}},
		{"ContainerRetrieve", func() *schemas.BifrostError {
			_, e := provider.ContainerRetrieve(ctx, keys, &schemas.BifrostContainerRetrieveRequest{})
			return e
		}},
		{"ContainerDelete", func() *schemas.BifrostError {
			_, e := provider.ContainerDelete(ctx, keys, &schemas.BifrostContainerDeleteRequest{})
			return e
		}},
		{"ContainerFileCreate", func() *schemas.BifrostError {
			_, e := provider.ContainerFileCreate(ctx, key, &schemas.BifrostContainerFileCreateRequest{})
			return e
		}},
		{"ContainerFileList", func() *schemas.BifrostError {
			_, e := provider.ContainerFileList(ctx, keys, &schemas.BifrostContainerFileListRequest{})
			return e
		}},
		{"ContainerFileRetrieve", func() *schemas.BifrostError {
			_, e := provider.ContainerFileRetrieve(ctx, keys, &schemas.BifrostContainerFileRetrieveRequest{})
			return e
		}},
		{"ContainerFileContent", func() *schemas.BifrostError {
			_, e := provider.ContainerFileContent(ctx, keys, &schemas.BifrostContainerFileContentRequest{})
			return e
		}},
		{"ContainerFileDelete", func() *schemas.BifrostError {
			_, e := provider.ContainerFileDelete(ctx, keys, &schemas.BifrostContainerFileDeleteRequest{})
			return e
		}},
		{"Passthrough", func() *schemas.BifrostError {
			_, e := provider.Passthrough(ctx, key, &schemas.BifrostPassthroughRequest{})
			return e
		}},
		{"PassthroughStream", func() *schemas.BifrostError {
			_, e := provider.PassthroughStream(ctx, noopPostHookRunner, finalizer, key, &schemas.BifrostPassthroughRequest{})
			return e
		}},
		{"CachedContentCreate", func() *schemas.BifrostError {
			_, e := provider.CachedContentCreate(ctx, key, &schemas.BifrostCachedContentCreateRequest{})
			return e
		}},
		{"CachedContentList", func() *schemas.BifrostError {
			_, e := provider.CachedContentList(ctx, keys, &schemas.BifrostCachedContentListRequest{})
			return e
		}},
		{"CachedContentRetrieve", func() *schemas.BifrostError {
			_, e := provider.CachedContentRetrieve(ctx, keys, &schemas.BifrostCachedContentRetrieveRequest{})
			return e
		}},
		{"CachedContentUpdate", func() *schemas.BifrostError {
			_, e := provider.CachedContentUpdate(ctx, keys, &schemas.BifrostCachedContentUpdateRequest{})
			return e
		}},
		{"CachedContentDelete", func() *schemas.BifrostError {
			_, e := provider.CachedContentDelete(ctx, keys, &schemas.BifrostCachedContentDeleteRequest{})
			return e
		}},
	}

	for _, tc := range cases {
		bifrostErr := tc.call()
		require.NotNil(t, bifrostErr, tc.name)
		require.Equal(t, schemas.Ptr("unsupported_operation"), bifrostErr.Error.Code, tc.name)
		require.Contains(t, bifrostErr.Error.Message, "is not supported by omlx provider", tc.name)
		require.Equal(t, schemas.Omlx, bifrostErr.ExtraFields.Provider, tc.name)
	}
}

// --- request-path benchmarks ------------------------------------------------
//
// The omlx handlers (ChatCompletion, Responses, Rerank) spend their per-request
// cost in two places: converting the Bifrost request to the provider body and
// encoding it, and decoding the provider reply back into Bifrost types. The
// handlers themselves wrap those in an HTTP round trip, so a full-handler
// benchmark would measure the mock server rather than the provider. These
// benchmarks pin the offline half of each path with fixed fixtures: the same
// converters and the same marshal/merge the handler runs, minus the socket.

// BenchmarkOmlxChatCompletionRequestPath measures omlx's chat request conversion
// and encoding: the openai-compatible body the handler builds, its JSON encode,
// and the extra-param merge omlx forces on every request.
func BenchmarkOmlxChatCompletionRequestPath(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	request := omlxUserChatRequest(schemas.Omlx, map[string]interface{}{
		"chat_template_kwargs": map[string]interface{}{"enable_thinking": false},
	})
	b.ReportAllocs()
	for b.Loop() {
		body, bifrostErr := providerUtils.CheckContextAndGetRequestBodyFromInterface(ctx, request,
			func() (providerUtils.RequestBodyWithExtraParams, error) {
				return openai.ToOpenAIChatRequest(ctx, request), nil
			})
		if bifrostErr != nil {
			b.Fatal(bifrostErr.Error.Message)
		}
		if len(body) == 0 {
			b.Fatal("empty request body")
		}
	}
}

// BenchmarkOmlxChatCompletionResponsePath measures decoding an oMLX chat reply
// into the Bifrost response type, which is what the handler does with the body it
// reads back.
func BenchmarkOmlxChatCompletionResponsePath(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	body := []byte(omlxChatResponseBody)
	b.ReportAllocs()
	for b.Loop() {
		response := &schemas.BifrostChatResponse{}
		_, _, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, body, response, nil, false, false)
		if bifrostErr != nil {
			b.Fatal(bifrostErr.Error.Message)
		}
		if response.ID == "" {
			b.Fatal("response not decoded")
		}
	}
}

// BenchmarkOmlxResponsesRequestPath measures omlx's native responses request
// conversion and encoding, including the extra-param merge.
func BenchmarkOmlxResponsesRequestPath(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	request := omlxResponsesRequest(map[string]interface{}{
		"chat_template_kwargs": map[string]interface{}{"enable_thinking": false},
	})
	b.ReportAllocs()
	for b.Loop() {
		body, bifrostErr := providerUtils.CheckContextAndGetRequestBodyFromInterface(ctx, request,
			func() (providerUtils.RequestBodyWithExtraParams, error) {
				return openai.ToOpenAIResponsesRequest(ctx, request), nil
			})
		if bifrostErr != nil {
			b.Fatal(bifrostErr.Error.Message)
		}
		if len(body) == 0 {
			b.Fatal("empty request body")
		}
	}
}

// BenchmarkOmlxResponsesResponsePath measures decoding an oMLX native response
// object — reasoning summary item and assistant message included — into the
// Bifrost responses type.
func BenchmarkOmlxResponsesResponsePath(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	body := []byte(omlxResponsesResponseBody)
	b.ReportAllocs()
	for b.Loop() {
		response := &schemas.BifrostResponsesResponse{}
		_, _, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, body, response, nil, false, false)
		if bifrostErr != nil {
			b.Fatal(bifrostErr.Error.Message)
		}
		if response.ID == nil || *response.ID == "" {
			b.Fatal("response not decoded")
		}
	}
}

// BenchmarkOmlxRerankRequestPath measures omlx's native /v1/rerank body: the
// provider's own converter (vLLM's is not reusable — different wire names), its
// encode, and the extra-param merge.
func BenchmarkOmlxRerankRequestPath(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	request := newOmlxRerankRequest()
	b.ReportAllocs()
	for b.Loop() {
		body, bifrostErr := providerUtils.CheckContextAndGetRequestBodyFromInterface(ctx, request,
			func() (providerUtils.RequestBodyWithExtraParams, error) {
				return omlx.ToOmlxRerankRequest(request), nil
			})
		if bifrostErr != nil {
			b.Fatal(bifrostErr.Error.Message)
		}
		if len(body) == 0 {
			b.Fatal("empty request body")
		}
	}
}

// BenchmarkOmlxRerankResponsePath measures the rerank reply path: decoding the
// Cohere/Jina-shaped payload into the map the handler hands over, then converting
// it back to Bifrost with the request's documents attached.
func BenchmarkOmlxRerankResponsePath(b *testing.B) {
	body := []byte(omlxRerankResponseBody)
	request := newOmlxRerankRequest()
	b.ReportAllocs()
	for b.Loop() {
		payload := map[string]interface{}{}
		if err := json.Unmarshal(body, &payload); err != nil {
			b.Fatal(err)
		}
		response, err := vllm.ToBifrostRerankResponse(payload, request.Documents, true)
		if err != nil {
			b.Fatal(err)
		}
		if response == nil || len(response.Results) == 0 {
			b.Fatal("response not decoded")
		}
	}
}
