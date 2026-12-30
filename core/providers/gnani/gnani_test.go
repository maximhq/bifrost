package gnani_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/gnani"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func providerFor(t testing.TB, url string) *gnani.GnaniProvider {
	t.Helper()
	provider, err := gnani.NewGnaniProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: url, AllowPrivateNetwork: true}}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	return provider
}

func chatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{Provider: schemas.Gnani, Model: "evon-v3.5", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("Search for Pune.")}}}, Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{Type: "web_search"}}, Reasoning: &schemas.ChatReasoning{Enabled: new(true), MaxTokens: new(64)}}}
}

const completion = `{"id":"c1","object":"chat.completion","model":"evon-v3.5","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"पुणे [1] आहे [1]","reasoning":"Find the source.","web_search":{"sources":[{"id":1,"title":"Pune","url":"https://example.org/pune","snippet":"City in India"}]}}}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`

func TestEvonChat(t *testing.T) {
	for _, bearer := range []bool{false, true} {
		t.Run(fmt.Sprintf("bearer=%v", bearer), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" || r.Method != "POST" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				native, auth := r.Header.Get("X-API-Key-ID"), r.Header.Get("Authorization")
				if bearer && (auth != "Bearer selected" || native != "") || !bearer && (native != "selected" || auth != "") {
					t.Error("incorrect authentication scheme")
				}
				body, _ := io.ReadAll(r.Body)
				if gjson.GetBytes(body, "tools.0.type").String() != "web_search" {
					t.Error("Evon built-in web search tool was dropped")
				}
				if gjson.GetBytes(body, "model").String() != "evon-v3.5" || gjson.GetBytes(body, "reasoning_budget").Int() != 64 || !gjson.GetBytes(body, "enable_thinking").Bool() {
					t.Errorf("unexpected request body %s", body)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, completion)
			}))
			defer server.Close()
			provider := providerFor(t, server.URL)
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
			result, err := provider.ChatCompletion(ctx, schemas.Key{Value: *schemas.NewSecretVar("selected"), UseOpenAIEndpoints: new(bearer)}, chatRequest())
			require.Nil(t, err)
			require.Equal(t, 7, result.Usage.TotalTokens)
			require.Equal(t, []string{"https://example.org/pune"}, result.Citations)
			require.Equal(t, "City in India", *result.SearchResults[0].Snippet)
			m := result.Choices[0].Message
			require.Equal(t, "Find the source.", *m.Reasoning)
			require.Len(t, m.Annotations, 2)
			require.Equal(t, 13, m.Annotations[1].URLCitation.StartIndex)
			require.Equal(t, 16, m.Annotations[1].URLCitation.EndIndex)
			require.Equal(t, 5, m.Annotations[0].URLCitation.StartIndex)
			require.Equal(t, 8, m.Annotations[0].URLCitation.EndIndex)
		})
	}
}

func TestEvonStreamingToolRoundTrip(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(payload, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, choice := range []string{`{"delta":{"role":"assistant","reasoning":"look up"}}`, `{"delta":{"web_search":{"status":"completed","sources":[{"url":"https://example.org","title":"Source"}]}}}`, `{"delta":{"tool_calls":[{"index":0,"id":"call1","type":"function","function":{"name":"weather","arguments":"{"}}]}}`, `{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}`} {
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"model\":\"evon-v3.5\",\"object\":\"chat.completion.chunk\",\"choices\":[%s]}\n\n", choice)
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		if gjson.GetBytes(payload, "messages.1.tool_calls.0.id").String() != "call1" || gjson.GetBytes(payload, "messages.2.tool_call_id").String() != "call1" {
			t.Error("tool call or result lost")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, completion)
	}))
	defer server.Close()
	provider := providerFor(t, server.URL)
	ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := schemas.Key{Value: *schemas.NewSecretVar("k")}
	req := chatRequest()
	hooks := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	stream, err := provider.ChatCompletionStream(ctx, hooks, nil, key, req)
	require.Nil(t, err)
	var args, callID, name, thinking, finish string
	var sources []string
	for chunk := range stream {
		require.Nil(t, chunk.BifrostError)
		if chunk.BifrostChatResponse == nil {
			continue
		}
		sources = append(sources, chunk.BifrostChatResponse.Citations...)
		for _, c := range chunk.BifrostChatResponse.Choices {
			if c.FinishReason != nil {
				finish = *c.FinishReason
			}
			if c.ChatStreamResponseChoice == nil || c.Delta == nil {
				continue
			}
			if c.Delta.Reasoning != nil {
				thinking += *c.Delta.Reasoning
			}
			for _, call := range c.Delta.ToolCalls {
				if call.ID != nil {
					callID = *call.ID
				}
				if call.Function.Name != nil {
					name += *call.Function.Name
				}
				args += call.Function.Arguments
			}
		}
	}
	require.Equal(t, "{}", args)
	require.Equal(t, "call1", callID)
	require.Equal(t, "weather", name)
	require.Equal(t, "look up", thinking)
	require.Equal(t, "tool_calls", finish)
	require.Equal(t, []string{"https://example.org"}, sources)
	var messages []schemas.ChatMessage
	require.NoError(t, json.Unmarshal([]byte(`[{"role":"assistant","tool_calls":[{"type":"function","id":"call1","function":{"name":"weather","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call1","content":"rain"}]`), &messages))
	req.Input = append(req.Input, messages...)
	resp, err := provider.ChatCompletion(ctx, key, req)
	require.Nil(t, err)
	require.Equal(t, "पुणे [1] आहे [1]", *resp.Choices[0].Message.Content.ContentStr)
}

func TestGnaniUnfilteredModels(t *testing.T) {
	provider := providerFor(t, "https://unused.invalid")
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	key := schemas.Key{
		ID: "key", Models: []string{"custom"}, BlacklistedModels: []string{"evon-v3.5"},
		Aliases: schemas.KeyAliases{"evon-v3.5": {ModelID: "unknown"}, "custom": {ModelID: "evon-v3.5"}},
	}
	result, err := provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{Unfiltered: true})
	require.Nil(t, err)
	all := schemas.Key{ID: "key", Models: []string{"*"}}
	expected, err := provider.ListModels(ctx, []schemas.Key{all}, &schemas.BifrostListModelsRequest{})
	require.Nil(t, err)
	require.NotEmpty(t, expected.Data)
	require.ElementsMatch(t, expected.Data, result.Data)
}

func TestGnaniBlockAllModels(t *testing.T) {
	p := providerFor(t, "https://unused.invalid")
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	keys := []schemas.Key{{ID: "blocked", Models: []string{"*"}, BlacklistedModels: []string{"*"}}}
	result, err := p.ListModels(ctx, keys, &schemas.BifrostListModelsRequest{})
	require.Nil(t, err)
	require.Empty(t, result.Data)
	result, err = p.ListModels(ctx, keys, &schemas.BifrostListModelsRequest{Unfiltered: true})
	require.Nil(t, err)
	require.NotEmpty(t, result.Data)
}

func TestGnaniModelRestrictions(t *testing.T) {
	provider := providerFor(t, "https://unused.invalid")
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	key := schemas.Key{ID: "key", Models: []string{"evon-v3.5", "my-evon"}, Aliases: schemas.KeyAliases{"my-evon": {ModelID: "evon-v3.5"}, "future": {ModelID: "not-implemented"}}}
	result, err := provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{})
	require.Nil(t, err)
	var ids []string
	for _, m := range result.Data {
		ids = append(ids, m.ID)
	}
	require.ElementsMatch(t, []string{"gnani/evon-v3.5", "gnani/my-evon"}, ids)
	key.Aliases = schemas.KeyAliases{"evon-v3.5": {ModelID: "prisma-v3.0"}}
	result, err = provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{})
	require.Nil(t, err)
	var shadowed []schemas.Model
	for _, m := range result.Data {
		if m.ID == "gnani/evon-v3.5" {
			shadowed = append(shadowed, m)
		}
	}
	require.Len(t, shadowed, 1)
	require.Equal(t, new("prisma-v3.0"), shadowed[0].Alias)
	key.Aliases = schemas.KeyAliases{"evon-v3.5": {ModelID: "unknown"}}
	result, err = provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{})
	require.Nil(t, err)
	for _, m := range result.Data {
		require.NotEqual(t, "gnani/evon-v3.5", m.ID)
	}
	key.Models = []string{"my-evon", "other", "ghost"}
	key.Aliases = schemas.KeyAliases{"regex:^my-(.+)$": {ModelID: "$1-V3.5"}, "regex:^other$": {ModelID: "unknown"}}
	result, err = provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{})
	require.Nil(t, err)
	require.Len(t, result.Data, 1)
	require.Equal(t, "gnani/my-evon", result.Data[0].ID)
	require.Equal(t, "evon-V3.5", *result.Data[0].Alias)
	key.BlacklistedModels = []string{"my-evon"}
	result, err = provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{})
	require.Nil(t, err)
	require.Empty(t, result.Data)
	key.Models = []string{"*"}
	key.Aliases = nil
	key.BlacklistedModels = []string{"evon-v3.5", "prisma-v2.5", "prisma-v3.0", "timbre-v2.5", "timbre-v3.0", "vachana-vc-v1"}
	result, err = provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{})
	require.Nil(t, err)
	require.Empty(t, result.Data)
	_, err = provider.Embedding(ctx, key, nil)
	require.NotNil(t, err)
	_, err = provider.Responses(ctx, key, &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{PreviousResponseID: new("previous")}})
	require.NotNil(t, err)
	require.Equal(t, 400, *err.StatusCode)
}

func TestEvonResponsesWebSearchAndTokenBudget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if gjson.GetBytes(body, "tools.0.type").Str != "web_search" || gjson.GetBytes(body, "tool_choice").Str != "none" || gjson.GetBytes(body, "max_completion_tokens").Int() != 1 {
			t.Errorf("unexpected Evon request: %s", body)
		}
		if gjson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, completion)
	}))
	defer server.Close()
	p := providerFor(t, server.URL)
	ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := chatRequest().ToResponsesRequest()
	req.Params.Tools = []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearch}}
	req.Params.ToolChoice = &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: new("none")}
	req.Params.MaxOutputTokens = new(1)
	_, bErr := p.Responses(ctx, schemas.Key{}, req)
	require.Nil(t, bErr)
	hooks := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	stream, bErr := p.ResponsesStream(ctx, hooks, nil, schemas.Key{}, req)
	require.Nil(t, bErr)
	for chunk := range stream {
		require.Nil(t, chunk.BifrostError)
	}
	req.Params.Tools[0].ResponsesToolWebSearch = &schemas.ResponsesToolWebSearch{ExternalWebAccess: new(false)}
	_, bErr = p.Responses(ctx, schemas.Key{}, req)
	require.NotNil(t, bErr)
	require.Equal(t, 400, *bErr.StatusCode)

}

func TestEvonForwardsNewModelIDs(t *testing.T) {
	const model = "evon-next"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || gjson.GetBytes(body, "model").Str != model {
			t.Errorf("expected model %q on the wire, got %s (%v)", model, body, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"message":"unknown Evon model","code":"model_not_found"}}`)
	}))
	defer server.Close()
	ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := providerFor(t, server.URL)
	req := chatRequest()
	req.Model = model
	_, err := p.ChatCompletion(ctx, schemas.Key{}, req)
	require.NotNil(t, err)
	require.Equal(t, http.StatusNotFound, *err.StatusCode)
	_, err = p.ChatCompletionStream(ctx, nil, nil, schemas.Key{}, req)
	require.NotNil(t, err)
	require.Equal(t, http.StatusNotFound, *err.StatusCode)
	_, err = p.Responses(ctx, schemas.Key{}, req.ToResponsesRequest())
	require.NotNil(t, err)
	require.Equal(t, http.StatusNotFound, *err.StatusCode)
	_, err = p.ResponsesStream(ctx, nil, nil, schemas.Key{}, req.ToResponsesRequest())
	require.NotNil(t, err)
	require.Equal(t, http.StatusNotFound, *err.StatusCode)
}

func TestEvonCitationOffsetsExcludeMarkdownCode(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"inline and fenced code", "`arr[1]`\n```go\narr[1]\n```\n", ""},
		{"unmatched backtick", "Use a ` character. ", ""},
		{"escaped delimiters around prose", "Use \\` before ", " and \\` after."},
		{"different length runs", "Use `` then `arr[1]`. ", ""},
		{"nested literal backtick", "Use ``array `arr[1]` ``. ", ""},
		{"backslash inside code", "`arr[1]\\`. ", ""},
		{"longer closing fence", "\n```go\narr[1]\n````\n", ""},
		{"fence inside unordered list", "\n- Example:\n\n    ```go\n    arr[1]\n\n    arr[1]\n    ```\n\n", ""},
		{"fence inside ordered list", "\n12. Example:\n\n      ```go\n      arr[1]\n\n      arr[1]\n      ```\n\n", ""},
		{"tab-indented line inside list fence", "\n- Example:\n\n  ```go\n\tarr[1]\n  ```\n\n", ""},
		{"tab after list marker", "\n-\tExample:\n\n\t```go\n\tarr[1]\n\t```\n\n", ""},
		{"marker-only list item with tab", "\n\n- \t\n  ```go\n  arr[1]\n\n", ""},
		{"bare ordered list marker", "\n\n1.\n   ```go\n   arr[1]\n\n", ""},
		{"setext heading before unclosed fence", "", "\n\nHeading\n-\n  ```go\n  arr[1]\n\nAnswer [1]"},
		{"unclosed fence ends with quote", "\n\n> ```go\n> arr[1]\n\n", ""},
		{"closed fence in a quote", "\n\n> ```go\n> arr[1]\n> ```\n\n", ""},
		{"tilde fence", "\n~~~go\narr[1]\n~~~\n", ""},
		{"indented code", "\n\n    arr[1]\n\n", ""},
		{"unclosed fence", "", "\n```go\narr[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "पुणे [1] " + tc.before
			answer := prefix + "उत्तर [1]" + tc.after
			encoded, err := json.Marshal(answer)
			require.NoError(t, err)
			body := strings.Replace(completion, `"पुणे [1] आहे [1]"`, string(encoded), 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p := providerFor(t, server.URL)
			chat, bErr := p.ChatCompletion(ctx, schemas.Key{}, chatRequest())
			require.Nil(t, bErr)
			annotations := chat.Choices[0].Message.Annotations
			require.Len(t, annotations, 2)
			response, bErr := p.Responses(ctx, schemas.Key{}, chatRequest().ToResponsesRequest())
			require.Nil(t, bErr)
			var output []schemas.ResponsesOutputMessageContentTextAnnotation
			for _, item := range response.Output {
				for _, part := range item.Content.ContentBlocks {
					if part.Type == schemas.ResponsesOutputMessageContentTypeText {
						output = part.Annotations
					}
				}
			}
			require.Len(t, output, 2)
			for i, start := range []int{5, len([]rune(prefix + "उत्तर "))} {
				require.Equal(t, start, annotations[i].URLCitation.StartIndex)
				require.Equal(t, start, *output[i].StartIndex)
				require.Equal(t, start+3, *output[i].EndIndex)
				require.Equal(t, "url_citation", output[i].Type)
				require.Equal(t, "Pune", *output[i].Title)
				require.Equal(t, "https://example.org/pune", *output[i].URL)
			}
		})
	}
}

func TestEvonResponsesStreamRetainsSourceOnlyFrames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, choice := range []string{
			`{"delta":{"role":"assistant"}}`,
			`{"delta":{"web_search":{"sources":[{"id":1,"title":"Pune","url":"https://example.org/pune"}]}}}`,
			`{"delta":{"content":"पुणे [1]"}}`,
			`{"delta":{},"finish_reason":"stop"}`,
		} {
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"model\":\"evon-v3.5\",\"choices\":[%s]}\n\n", choice)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hooks := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	stream, err := providerFor(t, server.URL).ResponsesStream(ctx, hooks, nil, schemas.Key{}, chatRequest().ToResponsesRequest())
	require.Nil(t, err)
	var citations []string
	var results []schemas.SearchResult
	var completed *schemas.BifrostResponsesResponse
	for chunk := range stream {
		require.Nil(t, chunk.BifrostError)
		event := chunk.BifrostResponsesStreamResponse
		require.NotNil(t, event)
		if event.Type == schemas.ResponsesStreamResponseTypeCompleted {
			completed = event.Response
		} else {
			citations = append(citations, event.Citations...)
			results = append(results, event.SearchResults...)
		}
	}
	require.Equal(t, []string{"https://example.org/pune"}, citations)
	require.Len(t, results, 1)
	require.Equal(t, "Pune", results[0].Title)
	require.NotNil(t, completed)
	require.Equal(t, citations, completed.Citations)
	require.Equal(t, results, completed.SearchResults)
}

func TestEvonUpstreamErrors(t *testing.T) {
	for _, code := range []int{400, 401, 429, 500} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_, _ = fmt.Fprint(w, `{"error":{"message":"upstream rejected request"}}`)
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err := providerFor(t, server.URL).ChatCompletion(ctx, schemas.Key{}, chatRequest())
			require.NotNil(t, err)
			require.Equal(t, code, *err.StatusCode)
		})
	}
}

func TestGnani(t *testing.T) {
	if strings.TrimSpace(os.Getenv("GNANI_API_KEY")) == "" {
		t.Skip("live Gnani tests require GNANI_API_KEY")
	}
	client, ctx, cancel, err := llmtests.SetupTest()
	require.NoError(t, err)
	defer cancel()
	defer client.Shutdown()
	// The live account permits one active request. Finish each stream before the next call.
	t.Setenv("SKIP_PARALLEL_TESTS", "true")
	llmtests.RunAllComprehensiveTests(t, client, ctx, llmtests.ComprehensiveTestConfig{
		Provider: schemas.Gnani, ChatModel: "evon-v3.5", ResponsesMaxOutputTokens: new(512),
		Scenarios: llmtests.TestScenarios{SimpleChat: true, MultiTurnConversation: true, ToolCalls: true, ToolCallsStreaming: true, End2EndToolCalling: true, ListModels: true},
	})
	// The general stream fixture stops after 101 chunks and its Responses reasoning fixture
	// asks for 25,000 output tokens. Evon can emit thinking before text and has plan-specific limits.
	for _, effort := range []string{"none", "low"} {
		t.Run("Streaming/"+effort, func(t *testing.T) {
			// This account allows one request per second, with a burst of two.
			time.Sleep(time.Second)
			streamCtx, cancel := schemas.NewBifrostContextWithTimeout(ctx, 45*time.Second)
			defer cancel()
			req := &schemas.BifrostChatRequest{
				Provider: schemas.Gnani, Model: "evon-v3.5",
				Input:  []schemas.ChatMessage{llmtests.CreateBasicChatMessage("What is 19 plus 23? Answer with the numeral.")},
				Params: &schemas.ChatParameters{MaxCompletionTokens: new(512), Reasoning: &schemas.ChatReasoning{Effort: new(effort)}},
			}
			if effort != "none" {
				req.Params.Reasoning.MaxTokens = new(128)
			}
			stream, bErr := client.ChatCompletionStreamRequest(streamCtx, req)
			require.Nil(t, bErr)
			var answer, thinking strings.Builder
			for chunk := range stream {
				require.Nil(t, chunk.BifrostError)
				if chunk.BifrostChatResponse == nil {
					continue
				}
				for _, choice := range chunk.BifrostChatResponse.Choices {
					if choice.ChatStreamResponseChoice == nil || choice.Delta == nil {
						continue
					}
					if choice.Delta.Content != nil {
						answer.WriteString(*choice.Delta.Content)
					}
					if choice.Delta.Reasoning != nil {
						thinking.WriteString(*choice.Delta.Reasoning)
					}
				}
			}
			require.Contains(t, answer.String(), "42")
			require.Equal(t, effort != "none", thinking.Len() > 0)

			time.Sleep(time.Second)
			responsesCtx, stop := schemas.NewBifrostContextWithTimeout(ctx, 45*time.Second)
			defer stop()
			events, bErr := client.ResponsesStreamRequest(responsesCtx, req.ToResponsesRequest())
			require.Nil(t, bErr)
			answer.Reset()
			completed := false
			for chunk := range events {
				require.Nil(t, chunk.BifrostError)
				event := chunk.BifrostResponsesStreamResponse
				if event == nil {
					continue
				}
				if event.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta && event.Delta != nil {
					answer.WriteString(*event.Delta)
				}
				if event.Type == schemas.ResponsesStreamResponseTypeCompleted {
					completed = true
				}
			}
			require.True(t, completed)
			require.Contains(t, answer.String(), "42")
		})
	}
}

func TestGnaniStreamCancellationClosesUpstream(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses", "speech"} {
		t.Run(endpoint, func(t *testing.T) {
			disconnected := make(chan struct{})
			stop := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if endpoint == "speech" {
					_, _ = io.WriteString(w, "event: start\ndata: {}\n\nevent: chunk\ndata: {\"chunk_index\":0,\"audio\":\"AQI=\"}\n\n")
				} else {
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					close(disconnected)
				case <-stop:
				}
			}))
			defer server.Close()
			defer close(stop)
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			hooks := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return r, e
			}
			p := providerFor(t, server.URL)
			var stream chan *schemas.BifrostStreamChunk
			var err *schemas.BifrostError
			if endpoint == "speech" {
				stream, err = p.SpeechStream(ctx, hooks, nil, schemas.Key{}, timbreInput("timbre-v3.0", "Avinash"))
			} else if endpoint == "responses" {
				stream, err = p.ResponsesStream(ctx, hooks, nil, schemas.Key{}, chatRequest().ToResponsesRequest())
			} else {
				stream, err = p.ChatCompletionStream(ctx, hooks, nil, schemas.Key{}, chatRequest())
			}
			require.Nil(t, err)
			chunk := <-stream
			require.NotNil(t, chunk)
			require.Nil(t, chunk.BifrostError)
			cancel()
			select {
			case <-disconnected:
			case <-time.After(5 * time.Second):
				t.Fatal("the upstream connection stayed open after cancellation")
			}
			for range stream {
			}
		})
	}
}

func TestEvonStructuredOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || gjson.GetBytes(body, "response_format.json_schema.schema.properties.city.type").String() != "string" {
			t.Error("missing JSON schema")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"c","model":"evon-v3.5","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"{\"city\":\"Pune\"}"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	req := chatRequest()
	req.Params = &schemas.ChatParameters{ResponseFormat: new(any(map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "place", "schema": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]string{"type": "string"}}}}}))}
	result, bErr := providerFor(t, server.URL).ChatCompletion(ctx, schemas.Key{}, req)
	require.Nil(t, bErr)
	require.JSONEq(t, `{"city":"Pune"}`, *result.Choices[0].Message.Content.ContentStr)
}

func timbreInput(model, voice string) *schemas.BifrostSpeechRequest {
	return &schemas.BifrostSpeechRequest{Model: model, Input: &schemas.SpeechInput{Input: "Hello Pune"}, Params: &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: new(voice)}, ResponseFormat: "pcm", ExtraParams: map[string]any{"audio_config": map[string]any{"sample_rate": 16000}}}}
}

func TestTimbreFormatsAndVoices(t *testing.T) {
	for _, tc := range []struct{ model, voice string }{{"timbre-v2.5", "Nalini"}, {"timbre-v3.0", "Avinash"}} {
		t.Run(tc.model, func(t *testing.T) {
			src := []byte{0, 1, 0, 2}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/tts/inference", r.URL.Path)
				assert.Equal(t, "k", r.Header.Get("X-API-Key-ID"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, tc.model, gjson.GetBytes(body, "model").String())
				assert.Equal(t, tc.voice, gjson.GetBytes(body, "voice").String())
				assert.Equal(t, "raw", gjson.GetBytes(body, "audio_config.container").String())
				assert.Equal(t, int64(16000), gjson.GetBytes(body, "audio_config.sample_rate").Int())
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(src)
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
			defer cancel()
			req := timbreInput(tc.model, tc.voice)
			if tc.model == "timbre-v3.0" {
				req.Params.ResponseFormat = ""
				req.Params.ExtraParams["audio_config"].(map[string]any)["container"] = "raw"
			}
			result, bErr := providerFor(t, server.URL).Speech(ctx, schemas.Key{Value: *schemas.NewSecretVar("k")}, req)
			require.Nil(t, bErr)
			require.Equal(t, src, result.Audio)
			require.Equal(t, "raw", result.ResponseFormat)
			require.Equal(t, "application/octet-stream", result.ExtraFields.ProviderResponseHeaders["Content-Type"])
		})
	}
	provider := providerFor(t, "https://invalid.example")
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	for _, mutate := range []func(*schemas.BifrostSpeechRequest){
		func(r *schemas.BifrostSpeechRequest) { r.Params.VoiceConfig.Voice = new("Nalini") },
		func(r *schemas.BifrostSpeechRequest) { r.Input.Input = strings.Repeat("क", 2049) },
		func(r *schemas.BifrostSpeechRequest) { r.Params.Speed = new(1.7) },
		func(r *schemas.BifrostSpeechRequest) {
			r.Params.ExtraParams["audio_config"] = map[string]any{"sample_rate": 12345}
		},
	} {
		req := timbreInput("timbre-v3.0", "Shivani")
		mutate(req)
		_, err := provider.Speech(ctx, schemas.Key{}, req)
		require.NotNil(t, err)
		require.NotNil(t, err.StatusCode)
		require.Equal(t, 400, *err.StatusCode)
	}
}

func TestTimbreStalledErrorBody(t *testing.T) {
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	defer server.Close()
	defer close(stop)
	ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 100*time.Millisecond)
	_, err := providerFor(t, server.URL).SpeechStream(ctx, nil, nil, schemas.Key{}, timbreInput("timbre-v3.0", "Avinash"))
	require.NotNil(t, err)
	require.NoError(t, ctx.Err(), "the idle timeout should stop the read before the request deadline")
	require.Equal(t, "read Timbre error response", err.Error.Message)
}

func TestTimbreErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"detail":{"message":"invalid voice"},"debug":"private"}`)
	}))
	defer server.Close()
	p := providerFor(t, server.URL)
	req := timbreInput("timbre-v3.0", "Avinash")
	for _, stream := range []bool{false, true} {
		ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
		var err *schemas.BifrostError
		if stream {
			_, err = p.SpeechStream(ctx, nil, nil, schemas.Key{}, req)
		} else {
			_, err = p.Speech(ctx, schemas.Key{}, req)
		}
		cancel()
		require.NotNil(t, err)
		assert.Equal(t, "invalid voice", err.Error.Message)
		assert.Nil(t, err.ExtraFields.RawResponse)
	}
}

func TestTimbreSSE(t *testing.T) {
	const start = "event: start\ndata: {}\n\n"
	const a = "event: chunk\ndata: {\"chunk_index\":1,\"audio\":\"AQI=\"}\n\n"
	const b = "event: chunk\ndata: {\"chunk_index\":2,\"audio\":\"AwQ=\"}\n\n"
	const done = "event: complete\ndata: {\"chunk_index\":3,\"is_final\":true,\"audio\":\"\"}\n\n"
	for _, tc := range []struct {
		name, events string
		ok           bool
	}{
		{"complete", start + a + b + done + done, true},
		{"empty", start + strings.Replace(done, "3", "1", 1), false},
		{"unexpected final", start + strings.Replace(a, `"chunk_index"`, `"is_final":true,"chunk_index"`, 1) + b + done, false},
		{"premature eof", start + a, false},
		{"bad base64", start + strings.Replace(a, "AQI=", "!bad", 1), false},
		{"skipped index", start + b, false},
		{"upstream error", start + a + "event: error\ndata: {\"message\":\"synthesis failed\"}\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/tts/sse", r.URL.Path)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, tc.events)
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			ch, err := providerFor(t, server.URL).SpeechStream(ctx, func(_ *schemas.BifrostContext, res *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return res, e
			}, nil, schemas.Key{}, timbreInput("timbre-v3.0", "Avinash"))
			require.Nil(t, err)
			var out bytes.Buffer
			var terminals, failures int
			for c := range ch {
				if c.BifrostError != nil {
					failures++
					if tc.name == "premature eof" {
						require.False(t, c.BifrostError.IsBifrostError)
						require.Equal(t, 502, *c.BifrostError.StatusCode)
					}
					continue
				}
				if r := c.BifrostSpeechStreamResponse; r != nil {
					switch r.Type {
					case schemas.SpeechStreamResponseTypeDelta:
						out.Write(r.Audio)
					case schemas.SpeechStreamResponseTypeDone:
						terminals++
					}
				}
			}
			require.Equal(t, 1, terminals+failures)
			if tc.ok {
				require.Equal(t, 1, terminals)
				require.Equal(t, []byte{1, 2, 3, 4}, out.Bytes())
			} else {
				require.Equal(t, 1, failures)
			}
		})
	}
}
