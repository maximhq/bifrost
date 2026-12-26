package vertex

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
	"golang.org/x/oauth2"
)

type vertexEndpointTestLogger struct{}

func (vertexEndpointTestLogger) Debug(string, ...any)                   {}
func (vertexEndpointTestLogger) Info(string, ...any)                    {}
func (vertexEndpointTestLogger) Warn(string, ...any)                    {}
func (vertexEndpointTestLogger) Error(string, ...any)                   {}
func (vertexEndpointTestLogger) Fatal(string, ...any)                   {}
func (vertexEndpointTestLogger) SetLevel(schemas.LogLevel)              {}
func (vertexEndpointTestLogger) SetOutputType(schemas.LoggerOutputType) {}
func (vertexEndpointTestLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

func vertexOpenAIEndpointTestProvider(t testing.TB, handler http.Handler) (*VertexProvider, schemas.Key) {
	t.Helper()
	upstream := httptest.NewTLSServer(handler)
	t.Cleanup(upstream.Close)
	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 5}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, vertexEndpointTestLogger{})
	if err != nil {
		t.Fatal(err)
	}
	for _, client := range []*fasthttp.Client{provider.client, provider.streamingClient} {
		client.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", upstream.Listener.Addr().String()) }
		client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
		t.Cleanup(client.CloseIdleConnections)
	}
	key := schemas.Key{Value: *schemas.NewSecretVar("must-not-use-api-key"), VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID: *schemas.NewSecretVar("project-123"), Region: *schemas.NewSecretVar("us-west1"),
		AuthCredentials: *schemas.NewSecretVar("test-credentials"),
	}}
	provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	return provider, key
}

func TestVertexEndpointChat(t *testing.T) {
	for _, method := range []string{"raw_predict", "chat_completions"} {
		t.Run(method, func(t *testing.T) {
			type sent struct{ path, auth, body string }
			received := make(chan sent, 1)
			provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				received <- sent{r.URL.RequestURI(), r.Header.Get("Authorization"), string(data)}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chatcmpl-custom","object":"chat.completion","model":"1234567890","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
			}))
			var aliases schemas.KeyAliases
			if err := json.Unmarshal([]byte(`{"vllm":{"model_id":"1234567890","vertex_endpoint":{"endpoint_id":"2222222222","format":"openai_chat","method":"`+method+`"}}}`), &aliases); err != nil {
				t.Fatal(err)
			}
			alias := aliases["vllm"]
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "vllm", Config: &alias})
			response, bifrostErr := provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{
				Provider: schemas.Vertex, Model: alias.ModelID,
				Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
			})
			if bifrostErr != nil {
				t.Fatalf("chat completion: %v", bifrostErr)
			}
			call := <-received
			wantPath := "/v1/projects/project-123/locations/us-west1/endpoints/2222222222:rawPredict"
			if method == "chat_completions" {
				wantPath = "/v1beta1/projects/project-123/locations/us-west1/endpoints/2222222222/chat/completions"
			}
			if call.path != wantPath || call.auth != "Bearer test-token" {
				t.Fatalf("upstream = %s (%s), want %s with OAuth", call.path, call.auth, wantPath)
			}
			if gjson.Get(call.body, "model").String() != alias.ModelID || !gjson.Get(call.body, "messages").IsArray() || gjson.Get(call.body, "contents").Exists() {
				t.Fatalf("expected OpenAI request with served model preserved, got %s", call.body)
			}
			if response == nil || len(response.Choices) != 1 || response.Choices[0].Message.Content.ContentStr == nil || *response.Choices[0].Message.Content.ContentStr != "hello" {
				t.Fatalf("expected OpenAI chat response, got %+v", response)
			}
		})
	}
}

func BenchmarkVertexChatCompletionCommonCase(b *testing.B) {
	provider, key := vertexOpenAIEndpointTestProvider(b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}}`)
	}))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := provider.ChatCompletion(ctx, key, request); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVertexResponsesCommonCase(b *testing.B) {
	provider, key := vertexOpenAIEndpointTestProvider(b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}}`)
	}))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash", Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := provider.Responses(ctx, key, request); err != nil {
			b.Fatal(err)
		}
	}
}

func TestVertexEndpointResponsesAndStreaming(t *testing.T) {
	for _, method := range []schemas.VertexEndpointMethod{schemas.VertexEndpointRawPredict, schemas.VertexEndpointChatCompletions} {
		for _, route := range []string{"chat-stream", "responses", "responses-stream"} {
			for _, model := range []string{"gemma-custom", "claude-custom", "mistral-custom"} {
				t.Run(string(method)+"/"+route+"/"+model, func(t *testing.T) {
					type sent struct{ path, body, auth string }
					received := make(chan sent, 1)
					provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						data, _ := io.ReadAll(r.Body)
						received <- sent{r.URL.RequestURI(), string(data), r.Header.Get("Authorization")}
						if strings.HasSuffix(route, "stream") {
							w.Header().Set("Content-Type", "text/event-stream")
							_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-custom\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"custom\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n")
							_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-custom\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"custom\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
							_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-custom\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"custom\",\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"total_tokens\":3}}\n\ndata: [DONE]\n\n")
						} else {
							w.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(w, `{"id":"chatcmpl-custom","object":"chat.completion","model":"custom","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
						}
					}))
					ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
					alias := &schemas.AliasConfig{ModelID: model, ModelFamily: schemas.Ptr(schemas.ModelFamilyAnthropic), VertexAliasCfg: &schemas.VertexAliasCfg{
						VertexEndpoint: &schemas.VertexEndpoint{EndpointID: "2222222222", Format: schemas.VertexEndpointOpenAIChat, Method: method},
					}}
					ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "vllm", Config: alias})
					chat := &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: model, Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}}
					responses := &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: model, Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}}}
					noHooks := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
						return result, err
					}
					if route == "responses" {
						response, err := provider.Responses(ctx, key, responses)
						if err != nil || response == nil || len(response.Output) == 0 || response.Usage == nil {
							t.Fatalf("Responses conversion failed: response=%+v error=%v", response, err)
						}
					} else {
						var stream chan *schemas.BifrostStreamChunk
						var err *schemas.BifrostError
						if route == "responses-stream" {
							stream, err = provider.ResponsesStream(ctx, noHooks, nil, key, responses)
						} else {
							stream, err = provider.ChatCompletionStream(ctx, noHooks, nil, key, chat)
						}
						if err != nil {
							t.Fatal(err)
						}
						timer := time.NewTimer(5 * time.Second)
						defer timer.Stop()
						var text strings.Builder
						var hasUsage bool
					loop:
						for {
							select {
							case chunk, ok := <-stream:
								if !ok {
									break loop
								}
								if chunk.BifrostError != nil {
									t.Fatal(chunk.BifrostError)
								}
								if route == "responses-stream" {
									if chunk.BifrostResponsesStreamResponse == nil {
										t.Fatalf("expected Responses event: %+v", chunk)
									}
									encoded, _ := json.Marshal(chunk.BifrostResponsesStreamResponse)
									if gjson.GetBytes(encoded, "type").String() == "response.output_text.delta" {
										text.WriteString(gjson.GetBytes(encoded, "delta").String())
									}
									if gjson.GetBytes(encoded, "response.usage.total_tokens").Int() == 3 {
										hasUsage = true
									}
								} else if chunk.BifrostChatResponse != nil {
									for _, choice := range chunk.BifrostChatResponse.Choices {
										if choice.Delta != nil && choice.Delta.Content != nil {
											text.WriteString(*choice.Delta.Content)
										}
									}
									if chunk.BifrostChatResponse.Usage != nil && chunk.BifrostChatResponse.Usage.TotalTokens == 3 {
										hasUsage = true
									}
								}
							case <-timer.C:
								t.Fatal("stream did not finish")
							}
						}
						if text.String() != "hello" || !hasUsage {
							t.Fatalf("stream text=%q usage=%v", text.String(), hasUsage)
						}
					}
					call := <-received
					wantSuffix := ":rawPredict"
					if strings.HasSuffix(route, "stream") {
						wantSuffix = ":streamRawPredict"
					}
					if method == schemas.VertexEndpointChatCompletions {
						wantSuffix = "/chat/completions"
					}
					if !strings.HasSuffix(call.path, "endpoints/2222222222"+wantSuffix) || call.auth != "Bearer test-token" {
						t.Fatalf("wrong upstream call: %+v", call)
					}
					if gjson.Get(call.body, "model").String() != model || !gjson.Get(call.body, "messages").IsArray() || gjson.Get(call.body, "anthropic_version").Exists() {
						t.Fatalf("wrong wire format: %s", call.body)
					}
					if strings.HasSuffix(route, "stream") && !gjson.Get(call.body, "stream").Bool() {
						t.Fatalf("missing stream=true: %s", call.body)
					}
				})
			}
		}
	}
}

// TestVertexOpenAIPublisherResponses pins GPT-6 on Vertex to the openai publisher's native
// Responses endpoint, the only surface Vertex serves them on (chat/completions answers 404).
// Muse goes to the meta publisher the same way. gpt-oss stays on openapi.
func TestVertexOpenAIPublisherResponses(t *testing.T) {
	const completed = `{"type":"response.completed","sequence_number":3,"response":{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-6.2-sol","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Hi!","annotations":[]}]}],"usage":{"extra_properties":{"google":{"traffic_type":"ON_DEMAND"}},"input_tokens":7,"input_tokens_details":{"cached_tokens":0},"output_tokens":11,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":18}}}`
	for _, tc := range []struct {
		name, model, region, wantHost, wantPath, wantModel string
		stream                                             bool
	}{
		{"global", "gpt-6.2-sol", "global", "aiplatform.googleapis.com", "/v1/projects/project-123/locations/global/publishers/openai/v1/responses", "gpt-6.2-sol", false},
		{"global stream", "gpt-6.2-sol", "global", "aiplatform.googleapis.com", "/v1/projects/project-123/locations/global/publishers/openai/v1/responses", "gpt-6.2-sol", true},
		{"openai prefix is sent as given", "openai/gpt-6.2-astra", "global", "aiplatform.googleapis.com", "/v1/projects/project-123/locations/global/publishers/openai/v1/responses", "openai/gpt-6.2-astra", false},
		{"us multi-region key", "gpt-6.2-sol", "us", "aiplatform.us.rep.googleapis.com", "/v1/projects/project-123/locations/us/publishers/openai/v1/responses", "gpt-6.2-sol", true},
		{"muse on meta publisher", "muse-ember-1.1", "global", "aiplatform.googleapis.com", "/v1/projects/project-123/locations/global/publishers/meta/v1/responses", "muse-ember-1.1", false},
		{"muse stream", "muse-ember-1.1", "global", "aiplatform.googleapis.com", "/v1/projects/project-123/locations/global/publishers/meta/v1/responses", "muse-ember-1.1", true},
		{"muse returned model", "meta/muse-ember-1.1", "global", "aiplatform.googleapis.com", "/v1/projects/project-123/locations/global/publishers/meta/v1/responses", "muse-ember-1.1", false},
		{"muse returned model stream", "meta/muse-ember-1.0", "global", "aiplatform.googleapis.com", "/v1/projects/project-123/locations/global/publishers/meta/v1/responses", "muse-ember-1.0", true},
		{"xai keeps publisher", "xai/grok-4.20-non-reasoning", "global", "aiplatform.googleapis.com", "/v1beta1/projects/project-123/locations/global/endpoints/openapi/chat/completions", "xai/grok-4.20-non-reasoning", false},
		{"muse 1.0 stream", "muse-ember-1.0", "global", "aiplatform.googleapis.com", "/v1/projects/project-123/locations/global/publishers/meta/v1/responses", "muse-ember-1.0", true},
		{"gpt-oss stays on openapi", "openai/gpt-oss-120b-maas", "global", "aiplatform.googleapis.com", "/v1beta1/projects/project-123/locations/global/endpoints/openapi/chat/completions", "openai/gpt-oss-120b-maas", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type sent struct{ host, path, auth, body string }
			var mu sync.Mutex
			var calls []sent
			provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				mu.Lock()
				calls = append(calls, sent{r.Host, r.URL.RequestURI(), r.Header.Get("Authorization"), string(data)})
				mu.Unlock()
				switch {
				case strings.HasSuffix(r.URL.Path, "/chat/completions"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-oss-120b-maas","choices":[{"index":0,"message":{"role":"assistant","content":"Hi!"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":11,"total_tokens":18}}`)
				case tc.stream:
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":1,\"status\":\"in_progress\",\"model\":\"gpt-6.2-sol\",\"output\":[]}}\n\n")
					_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"Hi!\"}\n\n")
					_, _ = io.WriteString(w, "event: response.completed\ndata: "+completed+"\n\n")
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, gjson.Get(completed, "response").Raw)
				}
			}))
			key.VertexKeyConfig.Region = *schemas.NewSecretVar(tc.region)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			request := &schemas.BifrostResponsesRequest{
				Provider: schemas.Vertex, Model: tc.model,
				Input:  []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
				Params: &schemas.ResponsesParameters{Temperature: new(0.7)},
			}

			var text string
			var totalTokens int
			if tc.stream {
				noHooks := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					return result, err
				}
				stream, bifrostErr := provider.ResponsesStream(ctx, noHooks, nil, key, request)
				if bifrostErr != nil {
					t.Fatalf("ResponsesStream: %s", bifrostErr.GetErrorString())
				}
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
			loop:
				for {
					select {
					case chunk, ok := <-stream:
						if !ok {
							break loop
						}
						if chunk.BifrostError != nil {
							t.Fatalf("stream error: %s", chunk.BifrostError.GetErrorString())
						}
						event := chunk.BifrostResponsesStreamResponse
						if event == nil {
							t.Fatalf("expected Responses events, got %+v", chunk)
						}
						if event.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta && event.Delta != nil {
							text += *event.Delta
						}
						if event.Response != nil && event.Response.Usage != nil {
							totalTokens = event.Response.Usage.TotalTokens
						}
					case <-timer.C:
						t.Fatal("stream did not finish")
					}
				}
			} else {
				response, bifrostErr := provider.Responses(ctx, key, request)
				if bifrostErr != nil {
					t.Fatalf("Responses: %s", bifrostErr.GetErrorString())
				}
				if len(response.Output) > 0 && response.Output[0].Content != nil && len(response.Output[0].Content.ContentBlocks) > 0 && response.Output[0].Content.ContentBlocks[0].Text != nil {
					text = *response.Output[0].Content.ContentBlocks[0].Text
				}
				if response.Usage != nil {
					totalTokens = response.Usage.TotalTokens
				}
			}

			mu.Lock()
			got := calls
			mu.Unlock()
			if len(got) != 1 {
				t.Fatalf("upstream calls = %+v, want one", got)
			}
			call := got[0]
			if call.host != tc.wantHost || call.path != tc.wantPath || call.auth != "Bearer test-token" {
				t.Fatalf("upstream = %s%s (%s), want %s%s with OAuth", call.host, call.path, call.auth, tc.wantHost, tc.wantPath)
			}
			if got := gjson.Get(call.body, "model").String(); got != tc.wantModel {
				t.Fatalf("body model = %q, want %q: %s", got, tc.wantModel, call.body)
			}
			if text != "Hi!" || totalTokens != 18 {
				t.Fatalf("text=%q total_tokens=%d, want Hi! and 18", text, totalTokens)
			}
			if strings.HasSuffix(tc.wantPath, "/responses") {
				if !gjson.Get(call.body, "input").Exists() || gjson.Get(call.body, "messages").Exists() {
					t.Fatalf("expected a native Responses body, got %s", call.body)
				}
				// GPT-6 drops temperature; Muse accepts it (live 2026-12-09) and keeps it.
				if isMuse := strings.Contains(tc.wantPath, "/publishers/meta/"); gjson.Get(call.body, "temperature").Exists() != isMuse {
					t.Fatalf("temperature kept=%v, want %v: %s", !isMuse, isMuse, call.body)
				}
				if gjson.Get(call.body, "stream").Bool() != tc.stream {
					t.Fatalf("stream flag = %v, want %v: %s", gjson.Get(call.body, "stream").Bool(), tc.stream, call.body)
				}
			}
		})
	}
}

// TestVertexOpenAIPublisherDisableStore pins that openai_config.disable_store forces store=false on the
// publisher Responses API (GPT-6 and Muse), unary and streaming, and leaves the client's store alone when off.
func TestVertexOpenAIPublisherDisableStore(t *testing.T) {
	const completed = `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"m","output":[]}`
	for _, model := range []string{"gpt-6.2-sol", "muse-ember-1.1"} {
		for _, stream := range []bool{false, true} {
			for _, disable := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s stream=%v disable=%v", model, stream, disable), func(t *testing.T) {
					var mu sync.Mutex
					var body string
					provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						data, _ := io.ReadAll(r.Body)
						mu.Lock()
						body = string(data)
						mu.Unlock()
						if stream {
							w.Header().Set("Content-Type", "text/event-stream")
							_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":"+completed+"}\n\n")
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, completed)
					}))
					provider.disableStore = disable
					key.VertexKeyConfig.Region = *schemas.NewSecretVar("global")
					ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
					request := &schemas.BifrostResponsesRequest{
						Provider: schemas.Vertex, Model: model,
						Input:  []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
						Params: &schemas.ResponsesParameters{Store: new(true)},
					}
					if stream {
						noHooks := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
							return result, err
						}
						ch, bifrostErr := provider.ResponsesStream(ctx, noHooks, nil, key, request)
						if bifrostErr != nil {
							t.Fatalf("ResponsesStream: %s", bifrostErr.GetErrorString())
						}
						timer := time.NewTimer(5 * time.Second)
						defer timer.Stop()
					loop:
						for {
							select {
							case chunk, ok := <-ch:
								if !ok {
									break loop
								}
								if chunk.BifrostError != nil {
									t.Fatalf("stream error: %s", chunk.BifrostError.GetErrorString())
								}
							case <-timer.C:
								t.Fatal("stream did not finish")
							}
						}
					} else if _, bifrostErr := provider.Responses(ctx, key, request); bifrostErr != nil {
						t.Fatalf("Responses: %s", bifrostErr.GetErrorString())
					}
					mu.Lock()
					sent := body
					mu.Unlock()
					store := gjson.Get(sent, "store")
					if !store.Exists() || store.Bool() == disable {
						t.Fatalf("store = %s, want %v: %s", store.Raw, !disable, sent)
					}
				})
			}
		}
	}
}

// TestVertexOpenAIPublisherDeferredTools pins that Vertex GPT-6 never gets a hosted
// tool_search: Vertex rejects hosted tools, so deferred tools are left to the gateway's
// own search and go upstream as plain function tools.
func TestVertexOpenAIPublisherDeferredTools(t *testing.T) {
	if openai.SupportsToolSearch(schemas.Vertex, "gpt-6.2-sol") {
		t.Fatal("Vertex must not report native tool search, or the gateway search is skipped")
	}
	var mu sync.Mutex
	var bodies []string
	provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(data))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-6.2-sol","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	takeBody := func() string {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 1 {
			t.Fatalf("upstream calls = %d, want one", len(bodies))
		}
		body := bodies[0]
		bodies = nil
		return body
	}
	key.VertexKeyConfig.Region = *schemas.NewSecretVar("global")
	params := &schemas.ToolFunctionParameters{Type: "object"}
	tools := []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeFunction, Name: new("get_weather"), DeferLoading: new(true), ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params}},
		{Type: schemas.ResponsesToolTypeFunction, Name: new("get_time"), ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params}},
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if _, bifrostErr := provider.Responses(ctx, key, &schemas.BifrostResponsesRequest{
		Provider: schemas.Vertex, Model: "gpt-6.2-sol",
		Input:  []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
		Params: &schemas.ResponsesParameters{Tools: tools},
	}); bifrostErr != nil {
		t.Fatalf("Responses: %s", bifrostErr.GetErrorString())
	}
	body := takeBody()
	for _, tool := range gjson.Get(body, "tools").Array() {
		if tool.Get("type").String() != "function" || tool.Get("defer_loading").Exists() {
			t.Fatalf("expected plain function tools only, got %s", gjson.Get(body, "tools").Raw)
		}
	}
	if n := len(gjson.Get(body, "tools").Array()); n != 2 {
		t.Fatalf("expected the 2 function tools, got %d: %s", n, gjson.Get(body, "tools").Raw)
	}

	// A caller's own client tool_search is kept, and defer_loading still is not sent.
	clientSearch := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeToolSearch, ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{Execution: new(schemas.ToolSearchExecutionClient)}}
	if _, bifrostErr := provider.Responses(ctx, key, &schemas.BifrostResponsesRequest{
		Provider: schemas.Vertex, Model: "gpt-6.2-sol",
		Input:  []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
		Params: &schemas.ResponsesParameters{Tools: append(append([]schemas.ResponsesTool{}, tools...), clientSearch)},
	}); bifrostErr != nil {
		t.Fatalf("Responses with a client tool_search: %s", bifrostErr.GetErrorString())
	}
	body = takeBody()
	var kinds []string
	for _, tool := range gjson.Get(body, "tools").Array() {
		kinds = append(kinds, tool.Get("type").String()+"/"+tool.Get("execution").String())
		if tool.Get("defer_loading").Exists() {
			t.Fatalf("defer_loading must not reach Vertex: %s", gjson.Get(body, "tools").Raw)
		}
	}
	if !reflect.DeepEqual(kinds, []string{"function/", "function/", "tool_search/client"}) {
		t.Fatalf("tools on the wire = %v, want the two functions and the client tool_search", kinds)
	}
}

// TestVertexOpenAIPublisherDropsHostedTools pins that hosted tools, which Vertex rejects, never
// reach the openai publisher: they are left out, a tool_choice naming one is cleared, and the
// response lists what was dropped.
func TestVertexOpenAIPublisherDropsHostedTools(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(data))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-6.2-sol","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	key.VertexKeyConfig.Region = *schemas.NewSecretVar("global")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response, bifrostErr := provider.Responses(ctx, key, &schemas.BifrostResponsesRequest{
		Provider: schemas.Vertex, Model: "gpt-6.2-sol",
		Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeWebSearch},
				{Type: schemas.ResponsesToolTypeMCP},
				{Type: schemas.ResponsesToolTypeFunction, Name: new("get_weather"), ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}}},
			},
			ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{Type: schemas.ResponsesToolChoiceTypeWebSearchPreview}},
		},
	})
	if bifrostErr != nil {
		t.Fatalf("Responses: %s", bifrostErr.GetErrorString())
	}
	mu.Lock()
	got := bodies
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("upstream calls = %d, want one", len(got))
	}
	body := got[0]
	if tools := gjson.Get(body, "tools").Array(); len(tools) != 1 || tools[0].Get("type").String() != "function" {
		t.Fatalf("expected only the function tool upstream, got %s", gjson.Get(body, "tools").Raw)
	}
	if gjson.Get(body, "tool_choice").Exists() {
		t.Fatalf("a tool_choice naming a dropped tool must be cleared: %s", body)
	}
	if got := response.ExtraFields.DroppedUnsupportedTools; !reflect.DeepEqual(got, []string{"web_search", "mcp"}) {
		t.Fatalf("dropped_unsupported_tools = %v, want [web_search mcp]", got)
	}
}

var _ schemas.ResponsesLifecycleProvider = (*VertexProvider)(nil)

// TestVertexOpenAIPublisherResponsesLifecycle pins retrieve, delete and compact to the
// openai publisher's stored Responses API, and the verbs Vertex does not serve to
// unsupported_operation.
func TestVertexOpenAIPublisherResponsesLifecycle(t *testing.T) {
	const base = "/v1/projects/project-123/locations/global/publishers/openai/v1/responses"
	type sent struct{ method, path, auth, body string }
	var mu sync.Mutex
	var calls []sent
	provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, sent{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(data)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/compact"):
			_, _ = io.WriteString(w, `{"id":"resp_c","object":"response.compaction","created_at":1,"model":"gpt-6.2-sol","output":[{"id":"msg_1","type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"usage":{"input_tokens":3,"output_tokens":0,"total_tokens":3}}`)
		case r.Method == http.MethodDelete:
			_, _ = io.WriteString(w, `{"id":"resp_1","object":"response.deleted","deleted":true}`)
		case strings.HasSuffix(r.URL.Path, "/resp_missing"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"Response with id 'resp_missing' not found.","type":"invalid_request_error","param":null,"code":null}}`)
		default:
			_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-6.2-sol","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"pong","annotations":[]}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`)
		}
	}))
	key.VertexKeyConfig.Region = *schemas.NewSecretVar("global")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	take := func() []sent {
		mu.Lock()
		defer mu.Unlock()
		out := calls
		calls = nil
		return out
	}
	expectCall := func(t *testing.T, method, path string) sent {
		t.Helper()
		got := take()
		if len(got) != 1 || got[0].method != method || got[0].path != path || got[0].auth != "Bearer test-token" {
			t.Fatalf("upstream calls = %+v, want one %s %s with OAuth", got, method, path)
		}
		return got[0]
	}

	t.Run("retrieve sends no query", func(t *testing.T) {
		response, bifrostErr := provider.ResponsesRetrieve(ctx, key, &schemas.BifrostResponsesRetrieveRequest{
			Provider: schemas.Vertex, ResponseID: "resp_1", Include: []string{"reasoning.encrypted_content"}, StartingAfter: new(2),
		})
		if bifrostErr != nil {
			t.Fatalf("ResponsesRetrieve: %s", bifrostErr.GetErrorString())
		}
		expectCall(t, http.MethodGet, base+"/resp_1")
		if response.ID == nil || *response.ID != "resp_1" || response.Usage == nil || response.Usage.TotalTokens != 5 {
			t.Fatalf("unexpected retrieved response: %+v", response)
		}
	})
	t.Run("retrieve not found is a 404", func(t *testing.T) {
		_, bifrostErr := provider.ResponsesRetrieve(ctx, key, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.Vertex, ResponseID: "resp_missing"})
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusNotFound || !strings.Contains(bifrostErr.GetErrorString(), "not found") {
			t.Fatalf("expected the upstream 404, got %+v", bifrostErr)
		}
		expectCall(t, http.MethodGet, base+"/resp_missing")
	})
	t.Run("delete", func(t *testing.T) {
		response, bifrostErr := provider.ResponsesDelete(ctx, key, &schemas.BifrostResponsesDeleteRequest{Provider: schemas.Vertex, ResponseID: "resp_1"})
		if bifrostErr != nil {
			t.Fatalf("ResponsesDelete: %s", bifrostErr.GetErrorString())
		}
		expectCall(t, http.MethodDelete, base+"/resp_1")
		if response.ID != "resp_1" || !response.Deleted {
			t.Fatalf("unexpected delete response: %+v", response)
		}
	})
	t.Run("compact", func(t *testing.T) {
		response, bifrostErr := provider.Compaction(ctx, key, &schemas.BifrostCompactionRequest{
			Provider: schemas.Vertex, Model: "gpt-6.2-sol",
			Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
		})
		if bifrostErr != nil {
			t.Fatalf("Compaction: %s", bifrostErr.GetErrorString())
		}
		call := expectCall(t, http.MethodPost, base+"/compact")
		if got := gjson.Get(call.body, "model").String(); got != "gpt-6.2-sol" || !gjson.Get(call.body, "input").IsArray() {
			t.Fatalf("unexpected compact body: %s", call.body)
		}
		if response.Object != "response.compaction" || len(response.Output) != 1 || response.Usage == nil || response.Usage.TotalTokens != 3 {
			t.Fatalf("unexpected compaction response: %+v", response)
		}
	})
	t.Run("unsupported verbs make no upstream call", func(t *testing.T) {
		_, compactErr := provider.Compaction(ctx, key, &schemas.BifrostCompactionRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash"})
		_, streamErr := provider.ResponsesRetrieveStream(ctx, nil, nil, key, &schemas.BifrostResponsesRetrieveRequest{ResponseID: "resp_1"})
		_, cancelErr := provider.ResponsesCancel(ctx, key, &schemas.BifrostResponsesCancelRequest{ResponseID: "resp_1"})
		_, itemsErr := provider.ResponsesInputItems(ctx, key, &schemas.BifrostResponsesInputItemsRequest{ResponseID: "resp_1"})
		for name, err := range map[string]*schemas.BifrostError{"gemini compaction": compactErr, "retrieve stream": streamErr, "cancel": cancelErr, "input items": itemsErr} {
			if err == nil || err.Error == nil || err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
				t.Fatalf("%s: expected unsupported_operation, got %+v", name, err)
			}
		}
		if got := take(); len(got) != 0 {
			t.Fatalf("unexpected upstream calls %+v", got)
		}
	})
}

// TestVertexOpenAIPublisherLifecycleSearchesAliasPlaces pins that retrieve and delete find a response
// stored through a key alias that moves the model to another project or region: a lookup by id names
// no model, so every place the key's aliases point to is searched, global places first. Only global
// and the us multi-region serve the publisher, so any other location, which answers 5xx and would end
// the search, is never asked.
func TestVertexOpenAIPublisherLifecycleSearchesAliasPlaces(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.Host+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/locations/eu/"):
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "no healthy upstream")
		case strings.Contains(r.URL.Path, "/locations/us-west1/"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `[{"error":{"code":500,"message":"Internal error encountered.","status":"INTERNAL"}}]`)
		case strings.Contains(r.URL.Path, "/projects/project-123/"), strings.HasSuffix(r.URL.Path, "/resp_missing"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"Response with id 'resp_1' not found.","type":"invalid_request_error"}}`)
		case r.Method == http.MethodDelete:
			_, _ = io.WriteString(w, `{"id":"resp_1","object":"response.deleted","deleted":true}`)
		default:
			_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-6.2-sol","output":[]}`)
		}
	}))
	// Default place us-west1 answers 500; the global alias in project-123 has no such response; the
	// response lives where the second alias puts it, project-gpt at global.
	key.Aliases = schemas.KeyAliases{
		"a-gpt-global":        {ModelID: "gpt-6.2-sol", Region: schemas.NewSecretVar("global")},
		"b-gpt-other-project": {ModelID: "gpt-6.2-astra", ProjectID: schemas.NewSecretVar("project-gpt"), Region: schemas.NewSecretVar("global")},
	}
	reset := func() []string { mu.Lock(); defer mu.Unlock(); out := seen; seen = nil; return out }
	ctx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}

	retrieved, bifrostErr := provider.ResponsesRetrieve(ctx(), key, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.Vertex, ResponseID: "resp_1"})
	if bifrostErr != nil {
		t.Fatalf("ResponsesRetrieve: %s (calls %v)", bifrostErr.GetErrorString(), reset())
	}
	if retrieved.ID == nil || *retrieved.ID != "resp_1" {
		t.Fatalf("unexpected response %+v", retrieved)
	}
	want := []string{
		"GET aiplatform.googleapis.com/v1/projects/project-123/locations/global/publishers/openai/v1/responses/resp_1",
		"GET aiplatform.googleapis.com/v1/projects/project-gpt/locations/global/publishers/openai/v1/responses/resp_1",
	}
	if got := reset(); !reflect.DeepEqual(got, want) {
		t.Fatalf("retrieve calls = %v, want global places first, the regional default never reached: %v", got, want)
	}

	deleted, bifrostErr := provider.ResponsesDelete(ctx(), key, &schemas.BifrostResponsesDeleteRequest{Provider: schemas.Vertex, ResponseID: "resp_1"})
	if bifrostErr != nil || !deleted.Deleted {
		t.Fatalf("ResponsesDelete: %+v %v", deleted, bifrostErr)
	}
	if got := reset(); len(got) != 2 || !strings.HasSuffix(got[1], "/projects/project-gpt/locations/global/publishers/openai/v1/responses/resp_1") {
		t.Fatalf("delete calls = %v", got)
	}

	// An alias already resolved for the request names the one place to use.
	pinned := ctx()
	alias := key.Aliases["b-gpt-other-project"]
	pinned.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "b-gpt-other-project", Config: &alias})
	if _, bifrostErr := provider.ResponsesRetrieve(pinned, key, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.Vertex, ResponseID: "resp_1"}); bifrostErr != nil {
		t.Fatalf("ResponsesRetrieve with a resolved alias: %s", bifrostErr.GetErrorString())
	}
	if got := reset(); len(got) != 1 || !strings.Contains(got[0], "/projects/project-gpt/locations/global/") {
		t.Fatalf("resolved-alias calls = %v, want only project-gpt/global", got)
	}

	// An id stored in none of the key's places ends in a 404, so the search moves on to the next key:
	// the regional default, which serves no GPT-6 response and answers 500, is never asked.
	_, bifrostErr = provider.ResponsesRetrieve(ctx(), key, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.Vertex, ResponseID: "resp_missing"})
	calls := reset()
	if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusNotFound {
		t.Fatalf("missing id: error %+v, want a 404 (calls %v)", bifrostErr, calls)
	}
	if want := []string{
		"GET aiplatform.googleapis.com/v1/projects/project-123/locations/global/publishers/openai/v1/responses/resp_missing",
		"GET aiplatform.googleapis.com/v1/projects/project-gpt/locations/global/publishers/openai/v1/responses/resp_missing",
	}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("missing id calls = %v, want both global places in order and never the regional one: %v", calls, want)
	}

	// A key that names no region serves the publisher at global, so an alias to global in the same
	// project is the same place and both calls go there.
	regionless := key
	regionless.VertexKeyConfig = &schemas.VertexKeyConfig{ProjectID: *schemas.NewSecretVar("project-gpt"), AuthCredentials: key.VertexKeyConfig.AuthCredentials}
	regionless.Aliases = schemas.KeyAliases{"gpt": {ModelID: "gpt-6.2-sol", Region: schemas.NewSecretVar("global")}}
	if _, bifrostErr := provider.ResponsesRetrieve(ctx(), regionless, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.Vertex, ResponseID: "resp_1"}); bifrostErr != nil {
		t.Fatalf("ResponsesRetrieve with no key region: %s", bifrostErr.GetErrorString())
	}
	if got := reset(); len(got) != 1 || !strings.Contains(got[0], "/projects/project-gpt/locations/global/") {
		t.Fatalf("no-region retrieve calls = %v, want project-gpt/global", got)
	}
	if deleted, bifrostErr := provider.ResponsesDelete(ctx(), regionless, &schemas.BifrostResponsesDeleteRequest{Provider: schemas.Vertex, ResponseID: "resp_1"}); bifrostErr != nil || !deleted.Deleted {
		t.Fatalf("ResponsesDelete with no key region: %+v %v", deleted, bifrostErr)
	}
	if got := reset(); len(got) != 1 || !strings.Contains(got[0], "/projects/project-gpt/locations/global/") {
		t.Fatalf("no-region delete calls = %v, want project-gpt/global", got)
	}
	// With the id stored nowhere, the default place and the alias to it are searched once, not twice.
	if _, bifrostErr := provider.ResponsesRetrieve(ctx(), regionless, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.Vertex, ResponseID: "resp_missing"}); bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusNotFound {
		t.Fatalf("no-region missing retrieve: %+v, want a 404", bifrostErr)
	}
	if got := reset(); len(got) != 1 {
		t.Fatalf("no-region missing retrieve calls = %v, want one", got)
	}
	if _, bifrostErr := provider.ResponsesDelete(ctx(), regionless, &schemas.BifrostResponsesDeleteRequest{Provider: schemas.Vertex, ResponseID: "resp_missing"}); bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusNotFound {
		t.Fatalf("no-region missing delete: %+v, want a 404", bifrostErr)
	}
	if got := reset(); len(got) != 1 {
		t.Fatalf("no-region missing delete calls = %v, want one", got)
	}

	// Google serves the publisher only at global and the us multi-region, so a key in eu whose alias
	// moves GPT-6 to us is searched in us alone; the eu place, which answers 503, is never asked.
	euKey := key
	euKey.VertexKeyConfig = &schemas.VertexKeyConfig{ProjectID: *schemas.NewSecretVar("project-123"), Region: *schemas.NewSecretVar("eu"), AuthCredentials: key.VertexKeyConfig.AuthCredentials}
	euKey.Aliases = schemas.KeyAliases{"gpt-us": {ModelID: "gpt-6.2-sol", ProjectID: schemas.NewSecretVar("project-gpt"), Region: schemas.NewSecretVar("us")}}
	if _, bifrostErr := provider.ResponsesRetrieve(ctx(), euKey, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.Vertex, ResponseID: "resp_1"}); bifrostErr != nil {
		t.Fatalf("ResponsesRetrieve with an eu key and a us alias: %s (calls %v)", bifrostErr.GetErrorString(), reset())
	}
	if got, want := reset(), []string{"GET aiplatform.us.rep.googleapis.com/v1/projects/project-gpt/locations/us/publishers/openai/v1/responses/resp_1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("eu-key retrieve calls = %v, want %v", got, want)
	}
}

func TestVertexEndpointURL(t *testing.T) {
	key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{ProjectID: *schemas.NewSecretVar("key-project"), Region: *schemas.NewSecretVar("us-central1")}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Config: &schemas.AliasConfig{
		ProjectID: schemas.NewSecretVar("alias-project"), Region: schemas.NewSecretVar("us-west1"),
	}})
	url, err := openAIEndpointURL(ctx, key, &schemas.VertexEndpoint{EndpointID: "2222", Format: schemas.VertexEndpointOpenAIChat}, true)
	if err != nil || url != "https://us-west1-aiplatform.googleapis.com/v1/projects/alias-project/locations/us-west1/endpoints/2222:streamRawPredict" {
		t.Fatalf("url=%s error=%v", url, err)
	}
	for _, region := range []string{"", "global", "us", "eu", "evil.example/"} {
		key.VertexKeyConfig.Region = *schemas.NewSecretVar(region)
		if _, err := openAIEndpointURL(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), key, &schemas.VertexEndpoint{EndpointID: "2222", Format: schemas.VertexEndpointOpenAIChat}, false); err == nil {
			t.Errorf("accepted region %q", region)
		}
	}
}

func TestVertexEndpointErrorEvictsCredentials(t *testing.T) {
	provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":403,"message":"permission denied","status":"PERMISSION_DENIED"}}`)
	}))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Config: &schemas.AliasConfig{VertexAliasCfg: &schemas.VertexAliasCfg{VertexEndpoint: &schemas.VertexEndpoint{EndpointID: "2222", Format: schemas.VertexEndpointOpenAIChat}}}})
	_, err := provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "custom", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser}}})
	if err == nil || err.StatusCode == nil || *err.StatusCode != 403 || err.Error.Message != "permission denied" {
		t.Fatalf("wrong error: %v", err)
	}
	if _, ok := provider.tokenSources.Load(getClientKey(vertexCredentialIdentity(key))); ok {
		t.Fatal("credentials were not evicted")
	}
}

func BenchmarkVertexEndpointSelection(b *testing.B) {
	for _, configured := range []bool{false, true} {
		name := "standard"
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if configured {
			name = "custom"
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Config: &schemas.AliasConfig{VertexAliasCfg: &schemas.VertexAliasCfg{VertexEndpoint: &schemas.VertexEndpoint{EndpointID: "2222", Format: schemas.VertexEndpointOpenAIChat}}}})
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = schemas.GetVertexEndpoint(ctx)
			}
		})
	}
}

func TestGetVertexAPIHost(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		region   string
		expected string
	}{
		{
			name:     "global endpoint",
			region:   "global",
			expected: "aiplatform.googleapis.com",
		},
		{
			name:     "us multi-region pool endpoint",
			region:   "us",
			expected: "aiplatform.us.rep.googleapis.com",
		},
		{
			name:     "eu multi-region pool endpoint",
			region:   "eu",
			expected: "aiplatform.eu.rep.googleapis.com",
		},
		{
			name:     "single region endpoint",
			region:   "us-central1",
			expected: "us-central1-aiplatform.googleapis.com",
		},
		{
			name:     "single european region endpoint",
			region:   "europe-west1",
			expected: "europe-west1-aiplatform.googleapis.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual := getVertexAPIHost(tt.region)
			if actual != tt.expected {
				t.Fatalf("expected %q, got %q", tt.expected, actual)
			}
		})
	}
}

func TestVertexGeminiImageURLSchemesAllowGCS(t *testing.T) {
	result, err := gemini.ToGeminiChatCompletionRequestWithImageURLSchemes(nil, &schemas.BifrostChatRequest{
		Model: "gemini-3-flash-preview",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentBlocks: []schemas.ChatContentBlock{
						{
							Type: schemas.ChatContentBlockTypeImage,
							ImageURLStruct: &schemas.ChatInputImage{
								URL: "gs://my-bucket/xxx.png",
							},
						},
					},
				},
			},
		},
	}, geminiImageURLSchemes...)
	if err != nil {
		t.Fatalf("expected Vertex Gemini schemes to allow gs:// image URLs, got: %v", err)
	}
	if len(result.Contents) != 1 || len(result.Contents[0].Parts) != 1 || result.Contents[0].Parts[0].FileData == nil {
		t.Fatalf("expected one fileData part, got %#v", result.Contents)
	}
	if result.Contents[0].Parts[0].FileData.FileURI != "gs://my-bucket/xxx.png" {
		t.Fatalf("expected gs:// fileUri, got %q", result.Contents[0].Parts[0].FileData.FileURI)
	}
}

func TestIsVertexMultiRegionEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		region   string
		expected bool
	}{
		{region: "us", expected: true},
		{region: "eu", expected: true},
		{region: "global", expected: false},
		{region: "us-central1", expected: false},
		{region: "europe-west1", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.region, func(t *testing.T) {
			t.Parallel()

			actual := isVertexMultiRegionEndpoint(tt.region)
			if actual != tt.expected {
				t.Fatalf("expected %v, got %v", tt.expected, actual)
			}
		})
	}
}

func TestGetVertexPublisherModelURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		region   string
		expected string
	}{
		{
			name:     "global raw predict",
			region:   "global",
			expected: "https://aiplatform.googleapis.com/v1/projects/project-123/locations/global/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
		{
			name:     "us multi-region raw predict",
			region:   "us",
			expected: "https://aiplatform.us.rep.googleapis.com/v1/projects/project-123/locations/us/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
		{
			name:     "eu multi-region raw predict",
			region:   "eu",
			expected: "https://aiplatform.eu.rep.googleapis.com/v1/projects/project-123/locations/eu/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
		{
			name:     "single region raw predict",
			region:   "us-central1",
			expected: "https://us-central1-aiplatform.googleapis.com/v1/projects/project-123/locations/us-central1/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual := getVertexPublisherModelURL(tt.region, "v1", "project-123", "anthropic", "claude-opus-4-7", ":rawPredict")
			if actual != tt.expected {
				t.Fatalf("expected %q, got %q", tt.expected, actual)
			}
		})
	}
}

func TestGetVertexModelAwareAPIHost(t *testing.T) {
	// IsVertexMultiRegionOnlyModel asks the resolver for (Vertex, model).
	providerUtils.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider != schemas.Vertex {
			return nil
		}
		switch model {
		case "claude-opus-4-7":
			return &schemas.ModelCapabilities{IsVertexMultiRegionOnly: schemas.Ptr(true)}
		case "claude-sonnet-4-5":
			return &schemas.ModelCapabilities{IsVertexMultiRegionOnly: schemas.Ptr(false)}
		}
		return nil
	})
	t.Cleanup(func() { providerUtils.SetCapabilityResolver(nil) })

	tests := []struct {
		name              string
		region            string
		model             string
		forceSingleRegion bool
		expected          string
	}{
		{
			name:     "global endpoint ignores model flag",
			region:   "global",
			model:    "claude-opus-4-7",
			expected: "aiplatform.googleapis.com",
		},
		{
			name:     "us multi-region always uses rep host (flagged model)",
			region:   "us",
			model:    "claude-opus-4-7",
			expected: "aiplatform.us.rep.googleapis.com",
		},
		{
			name:     "eu multi-region always uses rep host (flagged model)",
			region:   "eu",
			model:    "claude-opus-4-7",
			expected: "aiplatform.eu.rep.googleapis.com",
		},
		{
			name:     "us multi-region always uses rep host (unflagged model)",
			region:   "us",
			model:    "claude-sonnet-4-5",
			expected: "aiplatform.us.rep.googleapis.com",
		},
		{
			name:     "eu multi-region always uses rep host (unknown model)",
			region:   "eu",
			model:    "some-unknown-model",
			expected: "aiplatform.eu.rep.googleapis.com",
		},
		{
			name:     "single region promotes flagged model to us multi-region pool",
			region:   "us-central1",
			model:    "claude-opus-4-7",
			expected: "aiplatform.us.rep.googleapis.com",
		},
		{
			name:     "single region promotes flagged model to eu multi-region pool",
			region:   "europe-west1",
			model:    "claude-opus-4-7",
			expected: "aiplatform.eu.rep.googleapis.com",
		},
		{
			name:     "asia region does NOT promote flagged model (no pool)",
			region:   "asia-southeast1",
			model:    "claude-opus-4-7",
			expected: "asia-southeast1-aiplatform.googleapis.com",
		},
		{
			name:     "me region does NOT promote flagged model (no pool)",
			region:   "me-west1",
			model:    "claude-opus-4-7",
			expected: "me-west1-aiplatform.googleapis.com",
		},
		{
			name:     "single region keeps standard host for unflagged model",
			region:   "us-central1",
			model:    "claude-sonnet-4-5",
			expected: "us-central1-aiplatform.googleapis.com",
		},
		{
			name:              "force single region skips us pool promotion for flagged model",
			region:            "us-east5",
			model:             "claude-opus-4-7",
			forceSingleRegion: true,
			expected:          "us-east5-aiplatform.googleapis.com",
		},
		{
			name:              "force single region skips eu pool promotion for flagged model",
			region:            "europe-west1",
			model:             "claude-opus-4-7",
			forceSingleRegion: true,
			expected:          "europe-west1-aiplatform.googleapis.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual := getVertexModelAwareAPIHost(tt.region, tt.model, tt.forceSingleRegion, nil)
			if actual != tt.expected {
				t.Fatalf("expected %q, got %q", tt.expected, actual)
			}
		})
	}
}

func TestGetVertexModelAwarePublisherModelURL(t *testing.T) {
	// IsVertexMultiRegionOnlyModel asks the resolver for (Vertex, model).
	providerUtils.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.Vertex && model == "claude-opus-4-7" {
			return &schemas.ModelCapabilities{IsVertexMultiRegionOnly: schemas.Ptr(true)}
		}
		return nil
	})
	t.Cleanup(func() { providerUtils.SetCapabilityResolver(nil) })

	tests := []struct {
		name              string
		region            string
		model             string
		forceSingleRegion bool
		expected          string
	}{
		{
			name:     "us multi-region flagged model gets rep host URL",
			region:   "us",
			model:    "claude-opus-4-7",
			expected: "https://aiplatform.us.rep.googleapis.com/v1/projects/project-123/locations/us/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
		{
			name:     "eu multi-region flagged model gets rep host URL",
			region:   "eu",
			model:    "claude-opus-4-7",
			expected: "https://aiplatform.eu.rep.googleapis.com/v1/projects/project-123/locations/eu/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
		{
			name:     "us multi-region unflagged model still gets rep host URL",
			region:   "us",
			model:    "claude-3-5-sonnet",
			expected: "https://aiplatform.us.rep.googleapis.com/v1/projects/project-123/locations/us/publishers/anthropic/models/claude-3-5-sonnet:rawPredict",
		},
		{
			name:     "single region flagged model gets promoted to us pool",
			region:   "us-central1",
			model:    "claude-opus-4-7",
			expected: "https://aiplatform.us.rep.googleapis.com/v1/projects/project-123/locations/us/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
		{
			name:     "single region europe flagged model gets promoted to eu pool",
			region:   "europe-west1",
			model:    "claude-opus-4-7",
			expected: "https://aiplatform.eu.rep.googleapis.com/v1/projects/project-123/locations/eu/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
		{
			name:     "single region unflagged model keeps standard host",
			region:   "us-central1",
			model:    "claude-3-5-sonnet",
			expected: "https://us-central1-aiplatform.googleapis.com/v1/projects/project-123/locations/us-central1/publishers/anthropic/models/claude-3-5-sonnet:rawPredict",
		},
		{
			name:              "force single region keeps flagged model on requested region host and path",
			region:            "us-east5",
			model:             "claude-opus-4-7",
			forceSingleRegion: true,
			expected:          "https://us-east5-aiplatform.googleapis.com/v1/projects/project-123/locations/us-east5/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual := getVertexModelAwarePublisherModelURL(tt.region, "v1", "project-123", "anthropic", tt.model, ":rawPredict", tt.forceSingleRegion, nil)
			if actual != tt.expected {
				t.Fatalf("expected %q, got %q", tt.expected, actual)
			}
		})
	}
}

func TestVertexRegionToPool(t *testing.T) {
	t.Parallel()

	tests := []struct {
		region       string
		expectedPool string
		expectedOK   bool
	}{
		{region: "us-central1", expectedPool: "us", expectedOK: true},
		{region: "us-east1", expectedPool: "us", expectedOK: true},
		{region: "us-east5", expectedPool: "us", expectedOK: true},
		{region: "europe-west1", expectedPool: "eu", expectedOK: true},
		{region: "europe-west4", expectedPool: "eu", expectedOK: true},
		{region: "asia-southeast1", expectedPool: "", expectedOK: false},
		{region: "me-west1", expectedPool: "", expectedOK: false},
		{region: "southamerica-east1", expectedPool: "", expectedOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.region, func(t *testing.T) {
			t.Parallel()

			pool, ok := vertexRegionToPool(tt.region)
			if ok != tt.expectedOK {
				t.Fatalf("expected ok=%v, got ok=%v", tt.expectedOK, ok)
			}
			if pool != tt.expectedPool {
				t.Fatalf("expected %q, got %q", tt.expectedPool, pool)
			}
		})
	}
}

// TestResolveVertexProjectID_AliasOverride verifies the per-alias ProjectID
// override lets one Vertex credential serve deployments across distinct GCP
// projects.
func TestResolveVertexProjectID_AliasOverride(t *testing.T) {
	keyProject := "key-level-project"
	aliasProject := "alias-level-project"
	key := schemas.Key{
		VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar(keyProject),
		},
	}

	if got := resolveVertexProjectID(nil, key); got != keyProject {
		t.Errorf("nil ctx: got %q, want key-level %q", got, keyProject)
	}

	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	if got := resolveVertexProjectID(ctx, key); got != keyProject {
		t.Errorf("empty ctx: got %q, want key-level %q", got, keyProject)
	}

	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID: "claude-sonnet-4-5",
			VertexAliasCfg: &schemas.VertexAliasCfg{
				ProjectID: schemas.NewSecretVar(aliasProject),
			},
		},
	})
	if got := resolveVertexProjectID(ctx, key); got != aliasProject {
		t.Errorf("alias override should win: got %q, want %q", got, aliasProject)
	}

	// Empty alias ProjectID falls through to key-level.
	ctx2 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx2.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "x",
		Config: &schemas.AliasConfig{
			ModelID: "x",
			VertexAliasCfg: &schemas.VertexAliasCfg{
				ProjectID: schemas.NewSecretVar(""),
			},
		},
	})
	if got := resolveVertexProjectID(ctx2, key); got != keyProject {
		t.Errorf("empty alias ProjectID should fall through: got %q, want %q", got, keyProject)
	}
}

// TestResolveVertexRegion_AliasOverride verifies the top-level
// AliasConfig.Region override for Vertex.
func TestResolveVertexRegion_AliasOverride(t *testing.T) {
	keyRegion := "us-central1"
	aliasRegion := "us-east5"
	key := schemas.Key{
		VertexKeyConfig: &schemas.VertexKeyConfig{
			Region: *schemas.NewSecretVar(keyRegion),
		},
	}

	if got := resolveVertexRegion(nil, key); got != keyRegion {
		t.Errorf("nil ctx: got %q, want %q", got, keyRegion)
	}

	ctx0 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	if got := resolveVertexRegion(ctx0, key); got != keyRegion {
		t.Errorf("empty ctx: got %q, want key-level %q", got, keyRegion)
	}

	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID: "claude-sonnet-4-5",
			Region:  schemas.NewSecretVar(aliasRegion),
		},
	})
	if got := resolveVertexRegion(ctx, key); got != aliasRegion {
		t.Errorf("alias Region should win: got %q, want %q", got, aliasRegion)
	}

	ctx2 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx2.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "x",
		Config: &schemas.AliasConfig{
			ModelID: "x",
			Region:  schemas.NewSecretVar(""),
		},
	})
	if got := resolveVertexRegion(ctx2, key); got != keyRegion {
		t.Errorf("empty alias Region should fall through: got %q, want %q", got, keyRegion)
	}
}

// TestResolveVertexProjectNumber_AliasOverride mirrors the ProjectID test.
func TestResolveVertexProjectNumber_AliasOverride(t *testing.T) {
	keyNumber := "111111"
	aliasNumber := "222222"
	key := schemas.Key{
		VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectNumber: *schemas.NewSecretVar(keyNumber),
		},
	}

	if got := resolveVertexProjectNumber(nil, key); got != keyNumber {
		t.Errorf("nil ctx: got %q, want %q", got, keyNumber)
	}

	ctx0 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	if got := resolveVertexProjectNumber(ctx0, key); got != keyNumber {
		t.Errorf("empty ctx: got %q, want key-level %q", got, keyNumber)
	}

	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "x",
		Config: &schemas.AliasConfig{
			ModelID: "x",
			VertexAliasCfg: &schemas.VertexAliasCfg{
				ProjectNumber: schemas.NewSecretVar(aliasNumber),
			},
		},
	})
	if got := resolveVertexProjectNumber(ctx, key); got != aliasNumber {
		t.Errorf("alias ProjectNumber should win: got %q, want %q", got, aliasNumber)
	}

	ctx2 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx2.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "x",
		Config: &schemas.AliasConfig{
			ModelID: "x",
			VertexAliasCfg: &schemas.VertexAliasCfg{
				ProjectNumber: schemas.NewSecretVar(""),
			},
		},
	})
	if got := resolveVertexProjectNumber(ctx2, key); got != keyNumber {
		t.Errorf("empty alias ProjectNumber should fall through: got %q, want %q", got, keyNumber)
	}
}

// TestResolveVertexForceSingleRegion_AliasOverride verifies the per-alias
// VertexAliasCfg.ForceSingleRegion (*bool) override: an explicit alias-level
// value wins over the key-level bool — including an alias false overriding a key
// true — while a nil alias value falls through to the key-level bool.
func TestResolveVertexForceSingleRegion_AliasOverride(t *testing.T) {
	keyForceTrue := schemas.Key{
		VertexKeyConfig: &schemas.VertexKeyConfig{ForceSingleRegion: true},
	}
	keyForceFalse := schemas.Key{
		VertexKeyConfig: &schemas.VertexKeyConfig{ForceSingleRegion: false},
	}

	// nil ctx uses the key-level value.
	if got := resolveVertexForceSingleRegion(nil, keyForceTrue); !got {
		t.Errorf("nil ctx: got %v, want key-level true", got)
	}

	// empty ctx (no resolved alias) uses the key-level value.
	ctx0 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	if got := resolveVertexForceSingleRegion(ctx0, keyForceFalse); got {
		t.Errorf("empty ctx: got %v, want key-level false", got)
	}

	// Alias-level true overrides key-level false.
	ctxTrue := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctxTrue.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID:        "claude-opus-4-7",
			VertexAliasCfg: &schemas.VertexAliasCfg{ForceSingleRegion: schemas.Ptr(true)},
		},
	})
	if got := resolveVertexForceSingleRegion(ctxTrue, keyForceFalse); !got {
		t.Errorf("alias true should win over key false: got %v, want true", got)
	}

	// Alias-level false overrides key-level true (explicit set beats nil).
	ctxFalse := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctxFalse.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID:        "claude-opus-4-7",
			VertexAliasCfg: &schemas.VertexAliasCfg{ForceSingleRegion: schemas.Ptr(false)},
		},
	})
	if got := resolveVertexForceSingleRegion(ctxFalse, keyForceTrue); got {
		t.Errorf("alias false should win over key true: got %v, want false", got)
	}

	// Alias present but ForceSingleRegion nil falls through to the key-level value.
	ctxNil := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctxNil.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID:        "claude-opus-4-7",
			VertexAliasCfg: &schemas.VertexAliasCfg{ForceSingleRegion: nil},
		},
	})
	if got := resolveVertexForceSingleRegion(ctxNil, keyForceTrue); !got {
		t.Errorf("nil alias value should fall through to key true: got %v, want true", got)
	}
}

// TestGeminiImageURLSchemesContract pins the exact allowlist that Vertex passes
// into the Gemini converter. vertex.go reuses geminiImageURLSchemes across
// ChatCompletion / ChatCompletionStream / Responses / ResponsesStream / CountTokens,
// so a regression that drops "gs" (or accidentally adds e.g. "file") is caught
// here without having to drive each provider entrypoint end-to-end.
func TestGeminiImageURLSchemesContract(t *testing.T) {
	want := []string{"http", "https", "gs"}
	if !reflect.DeepEqual(geminiImageURLSchemes, want) {
		t.Fatalf("geminiImageURLSchemes = %v, want %v", geminiImageURLSchemes, want)
	}
}

func TestVertexServiceTierHeaderValue_Gemini35FlashLiteFlex(t *testing.T) {
	t.Parallel()

	flex := schemas.BifrostServiceTierFlex
	if got := vertexServiceTierHeaderValue("global", "gemini-3.5-flash-lite", flex); got != "flex" {
		t.Fatalf("expected flex header for gemini-3.5-flash-lite on global, got %q", got)
	}
	if got := vertexServiceTierHeaderValue("us-central1", "gemini-3.5-flash-lite", flex); got != "" {
		t.Fatalf("expected no flex header outside global region, got %q", got)
	}
}

// TestVertexServiceTierHeaderValue_RegionGate pins Google's per-tier endpoint support:
// Priority PayGo on global, us and eu; Flex PayGo on global only; neither on a single region.
func TestVertexServiceTierHeaderValue_RegionGate(t *testing.T) {
	t.Parallel()

	priority := schemas.BifrostServiceTierPriority
	flex := schemas.BifrostServiceTierFlex
	cases := []struct {
		region string
		model  string
		tier   schemas.BifrostServiceTier
		want   string
	}{
		{"global", "gemini-4-carbon", priority, "priority"},
		{"us", "gemini-4-carbon", priority, "priority"},
		{"eu", "gemini-4-carbon", priority, "priority"},
		{"us-central1", "gemini-4-carbon", priority, ""},
		{"us", "gemini-4-argon", priority, "priority"},
		{"eu", "gemini-4-hydrogen", priority, "priority"},
		{"us", "gemini-3.8-flash", priority, "priority"},
		{"global", "gemini-3.8-flash", flex, "flex"},
		{"us", "gemini-3.8-flash", flex, ""},
		{"eu", "gemini-3.8-flash", flex, ""},
		{"global", "gemini-4-carbon", flex, ""},
		{"global", "gemini-4-carbon", schemas.BifrostServiceTierDefault, ""},
	}
	for _, tc := range cases {
		if got := vertexServiceTierHeaderValue(tc.region, tc.model, tc.tier); got != tc.want {
			t.Errorf("vertexServiceTierHeaderValue(%q, %q, %q) = %q, want %q", tc.region, tc.model, tc.tier, got, tc.want)
		}
	}
}

// TestClassifyURLSource pins the capability matrix this provider implements. Vertex
// serves two model families with different source support -- Claude-on-Vertex takes
// base64 only, Gemini-on-Vertex takes fileData.fileUri -- so the same URL is downloaded
// for one and forwarded for the other. Getting this wrong is invisible until a live
// request fails, which is how the gs:// regression shipped.
func TestClassifyURLSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		url       string
		anthropic bool
		want      urlSourceDisposition
	}{
		{name: "https to gemini is fetched", url: "https://example.com/a.pdf", want: urlSourceFetchHTTP},
		{name: "http to gemini is fetched", url: "http://example.com/a.pdf", want: urlSourceFetchHTTP},
		{name: "gcs to gemini is forwarded", url: "gs://bucket/clip.mp4", want: urlSourceForward},
		{name: "data uri to gemini is forwarded", url: "data:image/png;base64,iVBORw0KGgo=", want: urlSourceForward},
		{name: "youtube watch url to gemini is forwarded", url: "https://www.youtube.com/watch?v=abc123", want: urlSourceForward},
		{name: "bare youtube host to gemini is forwarded", url: "https://youtube.com/watch?v=abc123", want: urlSourceForward},
		{name: "mobile youtube url to gemini is forwarded", url: "https://m.youtube.com/watch?v=abc123", want: urlSourceForward},
		{name: "youtu.be short link to gemini is forwarded", url: "https://youtu.be/abc123", want: urlSourceForward},
		{name: "youtube host match ignores case", url: "https://WWW.YouTube.com/watch?v=abc123", want: urlSourceForward},
		{name: "lookalike youtube host to gemini is fetched", url: "https://youtube.com.example.com/watch?v=abc123", want: urlSourceFetchHTTP},
		{name: "youtube url to claude is still fetched", url: "https://www.youtube.com/watch?v=abc123", anthropic: true, want: urlSourceFetchHTTP},

		{name: "https to claude is fetched", url: "https://example.com/a.pdf", anthropic: true, want: urlSourceFetchHTTP},
		{name: "http to claude is fetched", url: "http://example.com/a.pdf", anthropic: true, want: urlSourceFetchHTTP},
		{name: "gcs to claude is fetched from storage", url: "gs://bucket/clip.mp4", anthropic: true, want: urlSourceFetchGCS},
		{name: "data uri to claude is forwarded", url: "data:image/png;base64,iVBORw0KGgo=", anthropic: true, want: urlSourceForward},

		// Schemes bifrost cannot fetch are still handed to the provider rather than
		// rejected here: bifrost does not decide what the provider accepts, and the
		// provider's own answer is the authoritative one.
		{name: "s3 is forwarded for gemini", url: "s3://bucket/a.pdf", want: urlSourceForward},
		{name: "s3 is forwarded for claude", url: "s3://bucket/a.pdf", anthropic: true, want: urlSourceForward},
		{name: "file scheme is forwarded", url: "file:///etc/passwd", want: urlSourceForward},
		{name: "scheme-less value is forwarded", url: "bucket/a.pdf", want: urlSourceForward},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := classifyURLSource(tt.url, tt.anthropic); got != tt.want {
				t.Fatalf("classifyURLSource(%q, anthropic=%v) = %v, want %v", tt.url, tt.anthropic, got, tt.want)
			}
		})
	}
}

// forwardedGeminiURLs are the URL forms a Gemini-family request must reach Vertex with
// intact. gs:// is the load-bearing case: downloading it fails outright today (the
// reported bug) and forwarding keeps large media out of the 25 MiB inline path.
// https is deliberately absent -- Vertex rejects a forwarded https fileUri, measured
// against harness 47.10, so it stays on the fetch path. YouTube is the https exception:
// Vertex reads it itself, and downloading it only yields the watch page. See classifyURLSource.
var forwardedGeminiURLs = []struct {
	name string
	url  string
}{
	{name: "gcs", url: "gs://my-bucket/video-eval/clip.mp4"},
	{name: "data uri", url: "data:image/png;base64,iVBORw0KGgo="},
	{name: "youtube", url: "https://www.youtube.com/watch?v=abc123"},
}

func TestInlineRemoteURLSourcesForwardsGeminiURLs(t *testing.T) {
	t.Parallel()

	for _, tc := range forwardedGeminiURLs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			provider := &VertexProvider{}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			fileURL := tc.url
			request := &schemas.BifrostChatRequest{
				Model: "gemini-3.1-pro-preview",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentBlocks: []schemas.ChatContentBlock{
								{
									Type: schemas.ChatContentBlockTypeFile,
									File: &schemas.ChatInputFile{FileURL: &fileURL},
								},
								{
									Type:           schemas.ChatContentBlockTypeImage,
									ImageURLStruct: &schemas.ChatInputImage{URL: tc.url},
								},
							},
						},
					},
				},
			}

			if err := provider.inlineRemoteURLSources(ctx, schemas.Key{}, request); err != nil {
				t.Fatalf("inlineRemoteURLSources(%q) returned error, want forward: %v", tc.url, err)
			}

			blocks := request.Input[0].Content.ContentBlocks
			if got := blocks[0].File.FileURL; got == nil || *got != tc.url {
				t.Errorf("file url = %v, want %q untouched", got, tc.url)
			}
			if blocks[0].File.FileData != nil {
				t.Errorf("file data = %q, want nil (nothing should have been fetched)", *blocks[0].File.FileData)
			}
			if got := blocks[1].ImageURLStruct.URL; got != tc.url {
				t.Errorf("image url = %q, want %q untouched", got, tc.url)
			}
		})
	}
}

func TestInlineDocumentURLsResponsesForwardsGeminiURLs(t *testing.T) {
	t.Parallel()

	for _, tc := range forwardedGeminiURLs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			provider := &VertexProvider{}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			fileURL := tc.url
			imageURL := tc.url
			role := schemas.ResponsesInputMessageRoleUser
			request := &schemas.BifrostResponsesRequest{
				Model: "gemini-3.1-pro-preview",
				Input: []schemas.ResponsesMessage{
					{
						Role: &role,
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
									ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &fileURL},
								},
								{
									Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
									ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &imageURL},
								},
							},
						},
					},
				},
			}

			if err := provider.inlineDocumentURLsResponses(ctx, schemas.Key{}, request); err != nil {
				t.Fatalf("inlineDocumentURLsResponses(%q) returned error, want forward: %v", tc.url, err)
			}

			blocks := request.Input[0].Content.ContentBlocks
			if got := blocks[0].ResponsesInputMessageContentBlockFile.FileURL; got == nil || *got != tc.url {
				t.Errorf("file url = %v, want %q untouched", got, tc.url)
			}
			if got := blocks[1].ResponsesInputMessageContentBlockImage.ImageURL; got == nil || *got != tc.url {
				t.Errorf("image url = %v, want %q untouched", got, tc.url)
			}
			// An unchanged URL alone does not prove the object was left alone: a
			// regression that fetched the bytes AND kept the URL would satisfy the two
			// checks above. FileData is what says nothing was downloaded, which is the
			// actual claim of this test. The chat twin already asserts it, so without
			// this the invariant is only half covered - and the uncovered half is the
			// Responses path.
			if got := blocks[0].ResponsesInputMessageContentBlockFile.FileData; got != nil {
				t.Errorf("file data = %v, want nil (the reference must be forwarded, not fetched)", *got)
			}
		})
	}
}

// TestForwardedGCSReferencesFollowTheKeyBucketList: a gs:// reference bound for a Gemini model is
// not downloaded by Bifrost. It is forwarded, and Vertex reads the object with the request key's
// credentials. That is still a read through this key, so a key that lists buckets forwards only
// what its list covers, as it does for an object Bifrost reads itself for a Claude model. A
// reference outside the list is refused with a 403 before anything is sent; one inside it, and
// any reference on a key with no list, is forwarded untouched.
func TestForwardedGCSReferencesFollowTheKeyBucketList(t *testing.T) {
	t.Parallel()

	listed := schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{
		{BucketName: "team-files", Prefix: "uploads/"},
	}}}}
	const inside, outside = "gs://team-files/uploads/clip.mp4", "gs://team-files/private/report.pdf"

	// inline runs one reference through both inliners, as a file block and as an image block,
	// and returns the error each gives with the URLs the request is left with.
	type outcome struct {
		name string
		err  error
		url  *string
	}
	inline := func(key schemas.Key, rawURL string) []outcome {
		provider := &VertexProvider{}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		var outcomes []outcome

		chatFile, chatImage := rawURL, rawURL
		chatFileReq := &schemas.BifrostChatRequest{Model: "gemini-3.1-pro-preview", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{FileURL: &chatFile}}}}}}}
		err := provider.inlineRemoteURLSources(ctx, key, chatFileReq)
		outcomes = append(outcomes, outcome{"chat file", err, chatFileReq.Input[0].Content.ContentBlocks[0].File.FileURL})
		chatImageReq := &schemas.BifrostChatRequest{Model: "gemini-3.1-pro-preview", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: chatImage}}}}}}}
		err = provider.inlineRemoteURLSources(ctx, key, chatImageReq)
		outcomes = append(outcomes, outcome{"chat image", err, &chatImageReq.Input[0].Content.ContentBlocks[0].ImageURLStruct.URL})

		role := schemas.ResponsesInputMessageRoleUser
		respFile, respImage := rawURL, rawURL
		respFileReq := &schemas.BifrostResponsesRequest{Model: "gemini-3.1-pro-preview", Input: []schemas.ResponsesMessage{{Role: &role,
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesInputMessageContentBlockTypeFile,
				ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &respFile}}}}}}}
		err = provider.inlineDocumentURLsResponses(ctx, key, respFileReq)
		outcomes = append(outcomes, outcome{"responses file", err, respFileReq.Input[0].Content.ContentBlocks[0].ResponsesInputMessageContentBlockFile.FileURL})
		respImageReq := &schemas.BifrostResponsesRequest{Model: "gemini-3.1-pro-preview", Input: []schemas.ResponsesMessage{{Role: &role,
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesInputMessageContentBlockTypeImage,
				ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &respImage}}}}}}}
		err = provider.inlineDocumentURLsResponses(ctx, key, respImageReq)
		outcomes = append(outcomes, outcome{"responses image", err, respImageReq.Input[0].Content.ContentBlocks[0].ResponsesInputMessageContentBlockImage.ImageURL})
		return outcomes
	}

	for _, got := range inline(listed, outside) {
		if got.err == nil {
			t.Errorf("%s: a reference outside the key's bucket list was forwarded", got.name)
			continue
		}
		refusal := inlineURLSourcesError("failed to inline URL sources", got.err)
		if refusal.StatusCode == nil || *refusal.StatusCode != http.StatusForbidden {
			t.Errorf("%s: expected the bucket list 403, got %+v (%v)", got.name, refusal.StatusCode, got.err)
		}
	}
	for label, key := range map[string]schemas.Key{"inside the list": listed, "no list": {}} {
		rawURL := inside
		if label == "no list" {
			rawURL = outside
		}
		for _, got := range inline(key, rawURL) {
			if got.err != nil {
				t.Errorf("%s, %s: refused, want forwarded: %v", label, got.name, got.err)
				continue
			}
			if got.url == nil || *got.url != rawURL {
				t.Errorf("%s, %s: url = %v, want %q forwarded untouched", label, got.name, got.url, rawURL)
			}
		}
	}
}

// TestRawGeminiBodyGCSReferencesFollowTheKeyBucketList: a raw request body is sent as written,
// so the typed blocks the inliners walk are not what Vertex reads. Every gs:// fileUri in the raw
// body, in either spelling Vertex accepts and at any depth, follows the key's bucket list the way
// a typed reference does: outside the list it is refused with a 403 before anything is sent,
// inside it (or on a key with no list) the body goes out untouched.
func TestRawGeminiBodyGCSReferencesFollowTheKeyBucketList(t *testing.T) {
	t.Parallel()

	listed := schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{
		{BucketName: "team-files", Prefix: "uploads/"},
	}}}}
	const inside, outside = "gs://team-files/uploads/clip.mp4", "gs://team-files/private/report.pdf"
	bodies := map[string]func(uri string) string{
		"contents fileData.fileUri": func(uri string) string {
			return `{"contents":[{"role":"user","parts":[{"text":"hi"},{"fileData":{"mimeType":"application/pdf","fileUri":"` + uri + `"}}]}]}`
		},
		"systemInstruction file_data.file_uri": func(uri string) string {
			return `{"system_instruction":{"parts":[{"file_data":{"mime_type":"application/pdf","file_uri":"` + uri + `"}}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
		},
	}

	// inline runs a raw body through both inliners with the raw-body flag set and no typed input,
	// which is how a raw-body request reaches them.
	inline := func(key schemas.Key, body string) map[string]error {
		provider := &VertexProvider{}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		chat := &schemas.BifrostChatRequest{Model: "gemini-3.1-pro-preview", RawRequestBody: []byte(body)}
		responses := &schemas.BifrostResponsesRequest{Model: "gemini-3.1-pro-preview", RawRequestBody: []byte(body)}
		errs := map[string]error{
			"chat":      provider.inlineRemoteURLSources(ctx, key, chat),
			"responses": provider.inlineDocumentURLsResponses(ctx, key, responses),
		}
		if string(chat.RawRequestBody) != body || string(responses.RawRequestBody) != body {
			t.Errorf("the raw body was rewritten: chat %s, responses %s", chat.RawRequestBody, responses.RawRequestBody)
		}
		return errs
	}

	for shape, body := range bodies {
		for path, err := range inline(listed, body(outside)) {
			if err == nil {
				t.Errorf("%s, %s: a raw-body reference outside the key's bucket list was sent", shape, path)
				continue
			}
			refusal := inlineURLSourcesError("failed to inline URL sources", err)
			if refusal.StatusCode == nil || *refusal.StatusCode != http.StatusForbidden {
				t.Errorf("%s, %s: expected the bucket list 403, got %+v (%v)", shape, path, refusal.StatusCode, err)
			}
		}
		for label, run := range map[string]map[string]error{
			"inside the list": inline(listed, body(inside)),
			"no list":         inline(schemas.Key{}, body(outside)),
			"https fileUri":   inline(listed, body("https://example.com/report.pdf")),
		} {
			for path, err := range run {
				if err != nil {
					t.Errorf("%s, %s, %s: refused, want sent as written: %v", shape, label, path, err)
				}
			}
		}
	}

	// extra_params are merged into the body after the inliners have run, so the body that is
	// sent is checked again: a fileUri the merge adds is refused before Vertex is called, on
	// every path whose body is a Gemini request.
	t.Run("a fileUri added by extra_params is refused before the request is sent", func(t *testing.T) {
		const model = "gemini-2.5-flash"
		contents := []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"fileData": map[string]any{"mimeType": "application/pdf", "fileUri": "gs://other-bucket/secret.pdf"}},
		}}}
		text := "hi"
		role := schemas.ResponsesInputMessageRoleUser
		chatRequest := func(extra map[string]any) *schemas.BifrostChatRequest {
			return &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: model,
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}},
				Params: &schemas.ChatParameters{ExtraParams: extra}}
		}
		responsesRequest := func(extra map[string]any) *schemas.BifrostResponsesRequest {
			return &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: model,
				Input:  []schemas.ResponsesMessage{{Role: &role, Content: &schemas.ResponsesMessageContent{ContentStr: &text}}},
				Params: &schemas.ResponsesParameters{ExtraParams: extra}}
		}
		embeddingRequest := func(extra map[string]any) *schemas.BifrostEmbeddingRequest {
			return &schemas.BifrostEmbeddingRequest{Provider: schemas.Vertex, Model: "gemini-embedding-2-preview",
				Input:  []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &text}}}},
				Params: &schemas.EmbeddingParameters{ExtraParams: extra}}
		}
		noopPostHook := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			return result, err
		}
		drain := func(stream chan *schemas.BifrostStreamChunk) {
			for range stream {
			}
		}
		calls := map[string]func(*VertexProvider, *schemas.BifrostContext, schemas.Key, map[string]any) *schemas.BifrostError{
			"chat": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				_, bifrostErr := p.ChatCompletion(ctx, key, chatRequest(extra))
				return bifrostErr
			},
			"chat stream": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				stream, bifrostErr := p.ChatCompletionStream(ctx, noopPostHook, nil, key, chatRequest(extra))
				if stream != nil {
					drain(stream)
				}
				return bifrostErr
			},
			"responses": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				_, bifrostErr := p.Responses(ctx, key, responsesRequest(extra))
				return bifrostErr
			},
			"responses stream": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				stream, bifrostErr := p.ResponsesStream(ctx, noopPostHook, nil, key, responsesRequest(extra))
				if stream != nil {
					drain(stream)
				}
				return bifrostErr
			},
			"count tokens": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				_, bifrostErr := p.CountTokens(ctx, key, responsesRequest(extra))
				return bifrostErr
			},
			"embedding": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				_, bifrostErr := p.Embedding(ctx, key, embeddingRequest(extra))
				return bifrostErr
			},
		}
		for name, call := range calls {
			t.Run(name, func(t *testing.T) {
				var upstreamCalls atomic.Int32
				provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					upstreamCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				}))
				key.ID = "listed"
				key.VertexKeyConfig.BatchGCSConfig = listed.VertexKeyConfig.BatchGCSConfig
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

				extra := map[string]any{"contents": contents}
				if name == "embedding" {
					extra = map[string]any{"content": map[string]any{"parts": contents[0].(map[string]any)["parts"]}}
				}
				bifrostErr := call(provider, ctx, key, extra)
				if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
					t.Fatalf("expected the bucket list 403 for a fileUri merged from extra_params, got %+v", bifrostErr)
				}
				if got := upstreamCalls.Load(); got != 0 {
					t.Fatalf("the request was sent to Vertex %d times, want 0", got)
				}
			})
		}
	})

	// A gs:// media URL on a Gemini embedding is forwarded as fileData.fileUri, so it follows the
	// key's bucket list like a chat file block does.
	t.Run("a gs embedding input outside the bucket list is refused", func(t *testing.T) {
		var upstreamCalls atomic.Int32
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			upstreamCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = listed.VertexKeyConfig.BatchGCSConfig
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
		_, bifrostErr := provider.Embedding(ctx, key, &schemas.BifrostEmbeddingRequest{Provider: schemas.Vertex, Model: "gemini-embedding-2-preview",
			Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{
				{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: new("gs://other-bucket/secret.png")}},
			}}}})
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected the bucket list 403, got %+v", bifrostErr)
		}
		if got := upstreamCalls.Load(); got != 0 {
			t.Fatalf("the request was sent to Vertex %d times, want 0", got)
		}
	})

	// Every value that starts with gs:// in the body Bifrost sends is held to the bucket list,
	// whatever field carries it, because Vertex reads or writes such values with the key's
	// credentials: media inputs on multimodal embeddings and Veo, the output folder of a Veo or
	// Imagen job, an Interactions input, or a field only extra_params name.
	t.Run("every gs value in the sent body follows the bucket list", func(t *testing.T) {
		const veo, imagen = "veo-3.1-generate-preview", "imagen-4.0-generate-001"
		text := "hi"
		role := schemas.ResponsesInputMessageRoleUser
		nested := map[string]any{"x_custom": map[string]any{"deep": []any{map[string]any{"anything": "gs://other-bucket/a.bin"}}}}
		chatRequest := func(extra map[string]any) *schemas.BifrostChatRequest {
			return &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash",
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}},
				Params: &schemas.ChatParameters{ExtraParams: extra}}
		}
		videoRequest := func(input *schemas.VideoGenerationInput, extra map[string]any) *schemas.BifrostVideoGenerationRequest {
			return &schemas.BifrostVideoGenerationRequest{Provider: schemas.Vertex, Model: veo, Input: input,
				Params: &schemas.VideoGenerationParameters{ExtraParams: extra}}
		}
		type call func(*VertexProvider, *schemas.BifrostContext, schemas.Key) *schemas.BifrostError
		embed := func(url string) call {
			return func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				_, bifrostErr := p.Embedding(ctx, key, &schemas.BifrostEmbeddingRequest{Provider: schemas.Vertex, Model: "multimodalembedding@001",
					Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{
						{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: new(url)}},
					}}}})
				return bifrostErr
			}
		}
		video := func(input *schemas.VideoGenerationInput, extra map[string]any) call {
			return func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				_, bifrostErr := p.VideoGeneration(ctx, key, videoRequest(input, extra))
				return bifrostErr
			}
		}
		chat := func(extra map[string]any) call {
			return func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				_, bifrostErr := p.ChatCompletion(ctx, key, chatRequest(extra))
				return bifrostErr
			}
		}
		refused := map[string]call{
			"multimodalembedding image gcsUri": embed("gs://other-bucket/x.png"),
			"veo lastFrame gcsUri": video(&schemas.VideoGenerationInput{Prompt: "a cat"},
				map[string]any{"lastFrame": map[string]any{"gcsUri": "gs://other-bucket/x.png", "mimeType": "image/png"}}),
			"veo input video uri":         video(&schemas.VideoGenerationInput{Prompt: "a cat", VideoURI: new("gs://other-bucket/in.mp4")}, nil),
			"veo storageURI output":       video(&schemas.VideoGenerationInput{Prompt: "a cat"}, map[string]any{"storageURI": "gs://other-bucket/out/"}),
			"veo output inside a sibling": video(&schemas.VideoGenerationInput{Prompt: "a cat"}, map[string]any{"storageURI": "gs://team-files/uploads-archive"}),
			"imagen storageUri output": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				_, bifrostErr := p.ImageGeneration(ctx, key, &schemas.BifrostImageGenerationRequest{Provider: schemas.Vertex, Model: imagen,
					Input: &schemas.ImageGenerationInput{Prompt: "a cat"}, Params: &schemas.ImageGenerationParameters{ExtraParams: map[string]any{"storageUri": "gs://other-bucket/out/"}}})
				return bifrostErr
			},
			"interactions nested extra_params": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				ctx.SetValue(schemas.BifrostContextKeyInteractionsAPI, true)
				_, bifrostErr := p.Responses(ctx, key, &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: "gemini-3.8-flash",
					Input:  []schemas.ResponsesMessage{{Role: &role, Content: &schemas.ResponsesMessageContent{ContentStr: &text}}},
					Params: &schemas.ResponsesParameters{ExtraParams: nested}})
				return bifrostErr
			},
			"chat nested unknown field": chat(nested),
			"chat upper-case scheme":    chat(map[string]any{"x_custom": "GS://other-bucket/a.bin"}),
		}
		for name, run := range refused {
			t.Run(name, func(t *testing.T) {
				var upstreamCalls atomic.Int32
				provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					upstreamCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				}))
				key.ID = "listed"
				key.VertexKeyConfig.BatchGCSConfig = listed.VertexKeyConfig.BatchGCSConfig
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
				bifrostErr := run(provider, ctx, key)
				if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
					t.Fatalf("expected the bucket list 403, got %+v", bifrostErr)
				}
				if got := upstreamCalls.Load(); got != 0 {
					t.Fatalf("the request was sent to Vertex %d times, want 0", got)
				}
			})
		}

		// paths names where a value must land in the sent body, unchanged. The Veo output folder
		// "uploads" sits inside the prefix "uploads/" only under the folder rule, so its arrival
		// shows the folder rule, not the object rule, was applied to it.
		sent := map[string]struct {
			listed bool
			run    call
			want   string
			paths  map[string]string
		}{
			"veo inputs and output inside the list": {true, video(&schemas.VideoGenerationInput{Prompt: "a cat"},
				map[string]any{"lastFrame": map[string]any{"gcsUri": "gs://team-files/uploads/frame.png", "mimeType": "image/png"}, "storageURI": "gs://team-files/uploads"}),
				"gs://team-files/uploads/frame.png", map[string]string{
					"instances.0.lastFrame.gcsUri": "gs://team-files/uploads/frame.png",
					"parameters.storageURI":        "gs://team-files/uploads",
				}},
			"multimodalembedding inside the list": {true, embed("gs://team-files/uploads/x.png"), "gs://team-files/uploads/x.png", nil},
			"a key with no bucket list":           {false, chat(nested), "gs://other-bucket/a.bin", nil},
		}
		for name, tc := range sent {
			t.Run(name, func(t *testing.T) {
				bodies := make(chan string, 1)
				provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					data, _ := io.ReadAll(r.Body)
					select {
					case bodies <- string(data):
					default:
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				}))
				if tc.listed {
					key.ID = "listed"
					key.VertexKeyConfig.BatchGCSConfig = listed.VertexKeyConfig.BatchGCSConfig
				}
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
				if bifrostErr := tc.run(provider, ctx, key); bifrostErr != nil && bifrostErr.StatusCode != nil && *bifrostErr.StatusCode == http.StatusForbidden {
					t.Fatalf("refused, want sent: %+v", bifrostErr.Error)
				}
				select {
				case body := <-bodies:
					if !strings.Contains(body, tc.want) {
						t.Fatalf("sent body %s does not carry %s unchanged", body, tc.want)
					}
					for path, want := range tc.paths {
						if got := gjson.Get(body, path).String(); got != want {
							t.Errorf("sent body %s = %q, want %q; body: %s", path, got, want, body)
						}
					}
				default:
					t.Fatal("the request never reached Vertex")
				}
			})
		}
	})
}

// TestInlineRemoteURLSourcesForwardsUnfetchableSchemes: a scheme bifrost cannot download
// is passed through untouched rather than rejected. Bifrost does not model which sources
// a provider accepts - the provider answers for itself, and its capabilities can change
// without a bifrost release.
func TestInlineRemoteURLSourcesForwardsUnfetchableSchemes(t *testing.T) {
	t.Parallel()

	for _, rawURL := range []string{"s3://my-bucket/doc.pdf", "bucket/doc.pdf", "file:///etc/passwd"} {
		t.Run(rawURL, func(t *testing.T) {
			t.Parallel()

			provider := &VertexProvider{}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			fileURL := rawURL
			request := &schemas.BifrostChatRequest{
				Model: "gemini-3.1-pro-preview",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentBlocks: []schemas.ChatContentBlock{
								{
									Type: schemas.ChatContentBlockTypeFile,
									File: &schemas.ChatInputFile{FileURL: &fileURL},
								},
							},
						},
					},
				},
			}

			if err := provider.inlineRemoteURLSources(ctx, schemas.Key{}, request); err != nil {
				t.Fatalf("inlineRemoteURLSources(%q) errored, want pass-through: %v", rawURL, err)
			}

			block := request.Input[0].Content.ContentBlocks[0]
			if got := block.File.FileURL; got == nil || *got != rawURL {
				t.Errorf("file url = %v, want %q forwarded untouched", got, rawURL)
			}
			if block.File.FileData != nil {
				t.Errorf("file data = %q, want nil: bifrost must not have fetched anything", *block.File.FileData)
			}
		})
	}
}

// TestVertexGeminiGCSFileURLSurvivesInlining is the end-to-end regression for the
// reported failure: a video file block carrying a gs:// URI must reach the Gemini
// converter intact and come out as a fileData part. TestVertexGeminiImageURLSchemesAllowGCS
// only exercises the converter in isolation, which is why the inliner running ahead of it
// went unnoticed.
func TestVertexGeminiGCSFileURLSurvivesInlining(t *testing.T) {
	t.Parallel()

	const gcsURI = "gs://dropbox-ml-dev-uploads/video-eval/clip.mp4"
	provider := &VertexProvider{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	fileURL := gcsURI
	fileType := "video/mp4"
	request := &schemas.BifrostChatRequest{
		Model: "gemini-3.1-pro-preview",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentBlocks: []schemas.ChatContentBlock{
						{
							Type: schemas.ChatContentBlockTypeFile,
							File: &schemas.ChatInputFile{FileURL: &fileURL, FileType: &fileType},
						},
					},
				},
			},
		},
	}

	if err := provider.inlineRemoteURLSources(ctx, schemas.Key{}, request); err != nil {
		t.Fatalf("inlineRemoteURLSources returned error for gs:// file source: %v", err)
	}

	result, err := gemini.ToGeminiChatCompletionRequestWithImageURLSchemes(ctx, request, geminiImageURLSchemes...)
	if err != nil {
		t.Fatalf("converting gs:// file source failed: %v", err)
	}
	if len(result.Contents) != 1 || len(result.Contents[0].Parts) != 1 {
		t.Fatalf("expected one part, got %#v", result.Contents)
	}
	part := result.Contents[0].Parts[0]
	if part.FileData == nil {
		t.Fatalf("expected a fileData part, got %#v", part)
	}
	if part.FileData.FileURI != gcsURI {
		t.Errorf("fileUri = %q, want %q", part.FileData.FileURI, gcsURI)
	}
	if part.FileData.MIMEType != fileType {
		t.Errorf("mimeType = %q, want %q", part.FileData.MIMEType, fileType)
	}
}

// TestVertexServiceTierReadsDatasheet covers the datasheet side of the tier gate.
// The published-prefix fallback is covered by the test above; these pin that a
// service_tiers list overrides it in both directions, and that the list is
// per-tier rather than a single on/off.
func TestVertexServiceTierReadsDatasheet(t *testing.T) {
	install := func(t *testing.T, model string, tiers []string) {
		t.Helper()
		schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, m string) *schemas.ModelCapabilities {
			if m != model {
				return nil
			}
			return &schemas.ModelCapabilities{ServiceTiers: tiers}
		})
		t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	}

	t.Run("list_opts_an_unlisted_model_in", func(t *testing.T) {
		const model = "gemini-4-hypothetical"
		install(t, model, []string{"priority"})

		if got := vertexServiceTierHeaderValue("global", model, schemas.BifrostServiceTierPriority); got != "priority" {
			t.Fatalf("expected priority header from service_tiers, got %q", got)
		}
		if got := vertexServiceTierHeaderValue("global", model, schemas.BifrostServiceTierFlex); got != "" {
			t.Fatalf("expected no flex header for a priority-only row, got %q", got)
		}
	})

	t.Run("list_opts_a_published_model_out", func(t *testing.T) {
		// gemini-2.5-pro is in vertexPriorityModels; an explicit list must win.
		const model = "gemini-2.5-pro"
		install(t, model, []string{"flex"})

		if got := vertexServiceTierHeaderValue("global", model, schemas.BifrostServiceTierPriority); got != "" {
			t.Fatalf("expected service_tiers to drop priority, got %q", got)
		}
		if got := vertexServiceTierHeaderValue("global", model, schemas.BifrostServiceTierFlex); got != "flex" {
			t.Fatalf("expected flex header from service_tiers, got %q", got)
		}
	})

	t.Run("region_gate_still_applies", func(t *testing.T) {
		const model = "gemini-4-hypothetical"
		install(t, model, []string{"priority"})

		if got := vertexServiceTierHeaderValue("us-central1", model, schemas.BifrostServiceTierPriority); got != "" {
			t.Fatalf("service tiers are not offered on single-region endpoints, got %q", got)
		}
		if got := vertexServiceTierHeaderValue("us", model, schemas.BifrostServiceTierPriority); got != "priority" {
			t.Fatalf("expected priority header on the us multi-region endpoint, got %q", got)
		}
	})
}

func TestIsAnthropicPassthroughPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		path string
		want bool
	}{
		{"/v1/projects/p/locations/global/publishers/anthropic/models/claude-sonnet-4-5@20250929:streamRawPredict", true},
		{"/v1/projects/p/locations/us-east5/publishers/anthropic/models/claude-opus-4-5:rawPredict", true},
		{"/projects/p/locations/global/publishers/ANTHROPIC/models/claude-sonnet-4-5:rawPredict", true},
		{"/v1/projects/p/locations/global/publishers/anthropic/models/claude-sonnet-4-5:streamRawPredict?alt=sse", true},
		{"/v1beta/projects/p/locations/us-central1/publishers/google/models/gemini-2.5-flash:streamGenerateContent", false},
		{"/v1beta/models/gemini-2.5-flash:generateContent", false},
		{"", false},
	}

	for _, tc := range cases {
		if got := isAnthropicPassthroughPath(tc.path); got != tc.want {
			t.Errorf("isAnthropicPassthroughPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// The Anthropic-on-Vertex stream carries usage in Messages events, which the Gemini parser
// drops — the empty token/cost half of issue #6073.
func TestVertexAnthropicPassthroughStreamUsage(t *testing.T) {
	t.Parallel()

	messageStart := []byte(`{"type":"message_start","message":{"usage":{"input_tokens":522,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}`)
	messageDelta := []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":522,"output_tokens":13,"output_tokens_details":{"thinking_tokens":0}}}`)

	path := "/v1/projects/p/locations/global/publishers/anthropic/models/claude-sonnet-4-5@20250929:streamRawPredict"
	if u := gemini.ExtractGeminiPassthroughUsage(path, nil, messageDelta); u != nil {
		t.Fatalf("gemini parser unexpectedly produced usage for an anthropic event: %+v", u)
	}

	acc := &anthropic.AnthropicPassthroughStreamUsage{}
	acc.ObserveEvent(messageStart)
	usage := acc.ObserveEvent(messageDelta)
	if usage == nil || usage.LLMUsage == nil {
		t.Fatalf("expected usage from anthropic accumulator, got %+v", usage)
	}
	if usage.LLMUsage.PromptTokens != 522 || usage.LLMUsage.CompletionTokens != 13 || usage.LLMUsage.TotalTokens != 535 {
		t.Fatalf("unexpected usage: %+v", usage.LLMUsage)
	}
}
func TestVertexResourceNamesStayOnExpectedEndpoint(t *testing.T) {
	t.Parallel()

	key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{ProjectID: *schemas.NewSecretVar("proj"), Region: *schemas.NewSecretVar("us-central1")}}
	validBatch := map[string]string{
		"123": "https://us-central1-aiplatform.googleapis.com/v1/projects/proj/locations/us-central1/batchPredictionJobs/123",
		// Vertex returns the project number, and the job may live in another region.
		"projects/987654321/locations/europe-west4/batchPredictionJobs/123": "https://europe-west4-aiplatform.googleapis.com/v1/projects/987654321/locations/europe-west4/batchPredictionJobs/123",
	}
	for id, want := range validBatch {
		got, bifrostErr := vertexBatchJobURL(key, id)
		if bifrostErr != nil || got != want {
			t.Fatalf("vertexBatchJobURL(%q) = %q, %v; want %q", id, got, bifrostErr, want)
		}
	}
	for _, id := range []string{
		"../endpoints",
		"123?x=1",
		"projects/p/locations/attacker.example#/batchPredictionJobs/1",
		"projects/p/locations/us-central1/endpoints/1",
		"projects/p/locations/us-central1/batchPredictionJobs/../endpoints",
		"projects/p/locations/us-central1/batchPredictionJobs/1/extra",
	} {
		if got, bifrostErr := vertexBatchJobURL(key, id); bifrostErr == nil {
			t.Fatalf("vertexBatchJobURL(%q) = %q, want error", id, got)
		}
	}

	operation := "projects/proj/locations/europe-west4/publishers/google/models/veo-3/operations/op-1"
	if got, bifrostErr := vertexVideoOperationURL(operation); bifrostErr != nil || got != "https://europe-west4-aiplatform.googleapis.com/v1/projects/proj/locations/europe-west4/publishers/google/models/veo-3:fetchPredictOperation" {
		t.Fatalf("vertexVideoOperationURL = %q, %v", got, bifrostErr)
	}
	for _, id := range []string{
		"projects/proj/locations/us-central1/../../endpoints/operations/op-1",
		"projects/proj/locations/attacker.example#/publishers/google/models/veo-3/operations/op-1",
	} {
		if got, bifrostErr := vertexVideoOperationURL(id); bifrostErr == nil {
			t.Fatalf("vertexVideoOperationURL(%q) = %q, want error", id, got)
		}
	}

	if got, bifrostErr := expandVertexCachedContentName("cachedContents/abc", "proj", "us-central1"); bifrostErr != nil || got != "projects/proj/locations/us-central1/cachedContents/abc" {
		t.Fatalf("expandVertexCachedContentName = %q, %v", got, bifrostErr)
	}
	if got, bifrostErr := expandVertexCachedContentName("projects/proj/locations/us-central1/cachedContents/../endpoints", "proj", "us-central1"); bifrostErr == nil {
		t.Fatalf("expandVertexCachedContentName accepted a traversal: %q", got)
	}
}

// A Veo operation lives in the region that created it, so polls must go there whatever region
// the selected key is configured for.
func TestVertexVideoPollUsesOperationRegion(t *testing.T) {
	var mu sync.Mutex
	var dialed []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		dialed = append(dialed, r.Host)
		mu.Unlock()
		http.Error(w, "recorded", http.StatusBadGateway)
	}))
	defer proxy.Close()

	config := &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10},
		ProxyConfig:   &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(proxy.URL)},
	}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}

	key := schemas.Key{
		Value:           *schemas.NewSecretVar("api-key"),
		VertexKeyConfig: &schemas.VertexKeyConfig{ProjectID: *schemas.NewSecretVar("proj"), Region: *schemas.NewSecretVar("us-east5")},
	}
	videoID := providerUtils.AddVideoIDProviderSuffix("projects/proj/locations/us-central1/publishers/google/models/veo-3.0-generate-001/operations/op-1", schemas.Vertex)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	if _, bifrostErr := provider.VideoRetrieve(ctx, key, &schemas.BifrostVideoRetrieveRequest{Provider: schemas.Vertex, ID: videoID}); bifrostErr == nil {
		t.Fatal("VideoRetrieve succeeded against the recording proxy")
	}
	if _, bifrostErr := provider.VideoDownload(ctx, key, &schemas.BifrostVideoDownloadRequest{Provider: schemas.Vertex, ID: videoID}); bifrostErr == nil {
		t.Fatal("VideoDownload succeeded against the recording proxy")
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"us-central1-aiplatform.googleapis.com:443", "us-central1-aiplatform.googleapis.com:443"}
	if !reflect.DeepEqual(dialed, want) {
		t.Fatalf("video polls dialed %v, want %v", dialed, want)
	}
}

// The /genai_passthrough router strips the API version with its prefix, so Vertex must build
// the upstream URL from the version the client addressed: Interactions exists only under v1beta1.
// Model calls keep the v1 they have always used.
func TestVertexPassthroughUsesClientAPIVersion(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"i-1"}`))
	}))
	defer upstream.Close()

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}
	for _, client := range []*fasthttp.Client{provider.client, provider.streamingClient} {
		client.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", upstream.Listener.Addr().String()) }
		client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
	}
	key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("proj"),
		Region:          *schemas.NewSecretVar("global"),
		AuthCredentials: *schemas.NewSecretVar("test-credentials"),
	}}
	provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	noHooks := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}

	interactions := "/projects/client-proj/locations/global/interactions"
	claudeStream := "/projects/client-proj/locations/global/publishers/anthropic/models/claude-sonnet-4-6:streamRawPredict"
	geminiGenerate := "/projects/client-proj/locations/global/publishers/google/models/gemini-2.5-flash:generateContent"
	for _, tc := range []struct {
		apiVersion string
		path       string
		want       string
	}{
		{"v1beta1", interactions, "/v1beta1/projects/proj/locations/global/interactions"},
		{"v1", interactions, "/v1/projects/proj/locations/global/interactions"},
		{"", interactions, "/v1/projects/proj/locations/global/interactions"},
		{"v1beta", interactions, "/v1/projects/proj/locations/global/interactions"}, // Gemini-only version; Vertex has no v1beta
		{"v2", interactions, "/v2/projects/proj/locations/global/interactions"},     // any other version is forwarded as sent
		// Model calls keep v1: Google's v1beta1 streamRawPredict answers 500 for Claude.
		{"v1beta1", claudeStream, "/v1/projects/proj/locations/global/publishers/anthropic/models/claude-sonnet-4-6:streamRawPredict"},
		{"v1beta1", geminiGenerate, "/v1/projects/proj/locations/global/publishers/google/models/gemini-2.5-flash:generateContent"},
	} {
		mu.Lock()
		paths = nil
		mu.Unlock()
		req := &schemas.BifrostPassthroughRequest{
			Method:      http.MethodPost,
			Path:        tc.path,
			APIVersion:  tc.apiVersion,
			Body:        []byte(`{"model":"gemini-3-flash","input":"hi"}`),
			SafeHeaders: map[string]string{"content-type": "application/json"},
		}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if _, bifrostErr := provider.Passthrough(ctx, key, req); bifrostErr != nil {
			t.Fatalf("Passthrough(%q, %s): %s", tc.apiVersion, tc.path, bifrostErr.GetErrorString())
		}
		stream, bifrostErr := provider.PassthroughStream(ctx, noHooks, nil, key, req)
		if bifrostErr != nil {
			t.Fatalf("PassthroughStream(%q, %s): %s", tc.apiVersion, tc.path, bifrostErr.GetErrorString())
		}
		for drained := false; !drained; {
			select {
			case _, ok := <-stream:
				drained = !ok
			case <-time.After(5 * time.Second):
				t.Fatalf("PassthroughStream(%q) did not finish", tc.apiVersion)
			}
		}

		mu.Lock()
		got := paths
		mu.Unlock()
		if want := []string{tc.want, tc.want}; !reflect.DeepEqual(got, want) {
			t.Errorf("APIVersion %q %s: upstream paths %v, want %v (unary and stream)", tc.apiVersion, tc.path, got, want)
		}
	}
}

// TestVertexPassthroughInteractionsReportsRun pins the Vertex route for stored interactions: a
// finished run's usage rides on ProviderJob, to be settled once, and never on PassthroughUsage,
// which governance and the request row would bill on every read. The poll path keeps the project
// prefix and version the client addressed, so the sweeper can read the run again.
func TestVertexPassthroughInteractionsReportsRun(t *testing.T) {
	const completed = `{"id":"i-1","agent":"deep-research-preview-04-2026","status":"completed","usage":{"total_input_tokens":1000,"total_output_tokens":50,"total_tokens":1050}}`
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("alt") == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"event_type\":\"interaction.completed\",\"interaction\":" + completed + "}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(completed))
	}))
	defer upstream.Close()

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}
	for _, client := range []*fasthttp.Client{provider.client, provider.streamingClient} {
		client.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", upstream.Listener.Addr().String()) }
		client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
	}
	key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("proj"),
		Region:          *schemas.NewSecretVar("global"),
		AuthCredentials: *schemas.NewSecretVar("test-credentials"),
	}}
	provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))

	const path = "/projects/client-proj/locations/global/interactions"
	checkJob := func(label string, resp *schemas.BifrostPassthroughResponse) {
		t.Helper()
		if resp == nil {
			t.Fatalf("%s: no response", label)
		}
		if resp.PassthroughUsage != nil {
			t.Fatalf("%s: PassthroughUsage=%+v, want none billed on the request", label, resp.PassthroughUsage)
		}
		job := resp.ProviderJob
		if job == nil || job.ID != "i-1" || !job.Created || !job.Terminal || job.PollPath != path+"/i-1" || job.APIVersion != "v1beta1" {
			t.Fatalf("%s: job=%+v, want the created, finished run polled at %s/i-1 under v1beta1", label, job, path)
		}
		if job.Usage == nil || job.Usage.LLMUsage == nil || job.Usage.LLMUsage.TotalTokens != 1050 {
			t.Fatalf("%s: job usage=%+v, want the run's usage", label, job.Usage)
		}
		if resp.ServedModel != "deep-research-preview-04-2026" {
			t.Fatalf("%s: served model=%q", label, resp.ServedModel)
		}
	}

	req := &schemas.BifrostPassthroughRequest{
		Method:      http.MethodPost,
		Path:        path,
		APIVersion:  "v1beta1",
		Body:        []byte(`{"agent":"deep-research-preview-04-2026","input":"hi"}`),
		SafeHeaders: map[string]string{"content-type": "application/json"},
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, bifrostErr := provider.Passthrough(ctx, key, req)
	if bifrostErr != nil {
		t.Fatalf("Passthrough: %s", bifrostErr.GetErrorString())
	}
	checkJob("unary", resp)

	streamReq := *req
	streamReq.RawQuery = "alt=sse"
	noHooks := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}
	stream, bifrostErr := provider.PassthroughStream(ctx, noHooks, nil, key, &streamReq)
	if bifrostErr != nil {
		t.Fatalf("PassthroughStream: %s", bifrostErr.GetErrorString())
	}
	var final *schemas.BifrostPassthroughResponse
	for drained := false; !drained; {
		select {
		case chunk, ok := <-stream:
			if !ok {
				drained = true
				break
			}
			if chunk.BifrostPassthroughResponse != nil && len(chunk.BifrostPassthroughResponse.Body) == 0 {
				final = chunk.BifrostPassthroughResponse
			}
		case <-time.After(5 * time.Second):
			t.Fatal("PassthroughStream did not finish")
		}
	}
	checkJob("stream", final)
}

// Muse and GPT-6 on Vertex are served by the meta and openai publishers' OpenAI-compatible Responses
// API, so passthrough usage is read from the Responses body, unary and streamed.
func TestVertexPublisherResponsesPassthroughUsage(t *testing.T) {
	const output = `"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"pong"}]}],`
	responses := map[string]string{
		"meta": `{"id":"resp_1","object":"response","model":"meta/muse-ember-1.1","status":"completed",` + output +
			`"usage":{"input_tokens":15,"input_tokens_details":{"cached_tokens":4},"output_tokens":46,"output_tokens_details":{"reasoning_tokens":36},"total_tokens":61,"extra_properties":{"google":{"traffic_type":"ON_DEMAND"}}}}`,
		"openai": `{"id":"resp_2","object":"response","model":"gpt-6.2-sol","status":"completed",` + output +
			`"usage":{"input_tokens":15,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":4,"cache_write_tokens_details":{"ttl_30m_tokens":4}},"output_tokens":46,"output_tokens_details":{"reasoning_tokens":36},"total_tokens":61,"extra_properties":{"google":{"traffic_type":"ON_DEMAND"}}}}`,
	}
	var mu sync.Mutex
	var paths []string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		response := responses["meta"]
		if strings.Contains(r.URL.Path, "/publishers/openai/") {
			response = responses["openai"]
		}
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + response + "}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(response))
	}))
	defer upstream.Close()

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}
	for _, client := range []*fasthttp.Client{provider.client, provider.streamingClient} {
		client.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", upstream.Listener.Addr().String()) }
		client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
	}
	key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("proj"),
		Region:          *schemas.NewSecretVar("global"),
		AuthCredentials: *schemas.NewSecretVar("test-credentials"),
	}}
	provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	noHooks := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}

	for _, tc := range []struct {
		publisher, model        string
		cachedRead, cachedWrite int
	}{
		{"meta", "muse-ember-1.1", 4, 0},
		{"openai", "gpt-6.2-sol", 0, 4},
	} {
		t.Run(tc.publisher, func(t *testing.T) {
			checkUsage := func(label string, resp *schemas.BifrostPassthroughResponse) {
				t.Helper()
				if resp == nil || resp.PassthroughUsage == nil || resp.PassthroughUsage.LLMUsage == nil {
					t.Fatalf("%s: no passthrough usage on %+v", label, resp)
				}
				u := resp.PassthroughUsage.LLMUsage
				if u.PromptTokens != 15 || u.CompletionTokens != 46 || u.TotalTokens != 61 {
					t.Fatalf("%s: usage=%+v, want 15 in / 46 out / 61 total", label, u)
				}
				if u.PromptTokensDetails == nil || u.PromptTokensDetails.CachedReadTokens != tc.cachedRead || u.PromptTokensDetails.CachedWriteTokens != tc.cachedWrite {
					t.Fatalf("%s: prompt details=%+v, want %d cache read / %d cache write", label, u.PromptTokensDetails, tc.cachedRead, tc.cachedWrite)
				}
				if u.CompletionTokensDetails == nil || u.CompletionTokensDetails.ReasoningTokens != 36 {
					t.Fatalf("%s: completion details=%+v, want 36 reasoning", label, u.CompletionTokensDetails)
				}
			}
			mu.Lock()
			paths = nil
			mu.Unlock()

			req := &schemas.BifrostPassthroughRequest{
				Method:      http.MethodPost,
				Path:        "/projects/client-proj/locations/global/publishers/" + tc.publisher + "/v1/responses",
				Body:        []byte(`{"model":"` + tc.model + `","input":"ping"}`),
				SafeHeaders: map[string]string{"content-type": "application/json"},
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp, bifrostErr := provider.Passthrough(ctx, key, req)
			if bifrostErr != nil {
				t.Fatalf("Passthrough: %s", bifrostErr.GetErrorString())
			}
			checkUsage("unary", resp)

			streamReq := *req
			streamReq.Body = []byte(`{"model":"` + tc.model + `","input":"ping","stream":true}`)
			stream, bifrostErr := provider.PassthroughStream(ctx, noHooks, nil, key, &streamReq)
			if bifrostErr != nil {
				t.Fatalf("PassthroughStream: %s", bifrostErr.GetErrorString())
			}
			var final *schemas.BifrostPassthroughResponse
			for drained := false; !drained; {
				select {
				case chunk, ok := <-stream:
					if !ok {
						drained = true
						break
					}
					if chunk.BifrostPassthroughResponse != nil && len(chunk.BifrostPassthroughResponse.Body) == 0 {
						final = chunk.BifrostPassthroughResponse
					}
				case <-time.After(5 * time.Second):
					t.Fatal("PassthroughStream did not finish")
				}
			}
			checkUsage("stream", final)

			mu.Lock()
			defer mu.Unlock()
			want := "/v1/projects/proj/locations/global/publishers/" + tc.publisher + "/v1/responses"
			if !reflect.DeepEqual(paths, []string{want, want}) {
				t.Fatalf("upstream paths %v, want %s for unary and stream", paths, want)
			}
		})
	}
}

func TestPassthroughWireFormat(t *testing.T) {
	tests := []struct {
		path string
		want schemas.ModelProvider
	}{
		{"/projects/p/locations/us-east5/publishers/anthropic/models/claude-sonnet-4-5:rawPredict", schemas.Anthropic},
		{"/projects/p/locations/us-east5/publishers/Anthropic/models/claude-sonnet-4-5:streamRawPredict?alt=sse", schemas.Anthropic},
		{"/projects/p/locations/us-central1/publishers/mistralai/models/mistral-large:rawPredict", schemas.Mistral},
		{"/projects/p/locations/us-central1/endpoints/openapi/chat/completions", schemas.OpenAI},
		{"/projects/p/locations/global/publishers/meta/v1/responses", schemas.OpenAI},
		{"/projects/p/locations/global/publishers/openai/v1/responses", schemas.OpenAI},
		{"/v1/projects/p/locations/global/publishers/openai/v1/responses", schemas.OpenAI},
		{"/v1/projects/p/locations/global/publishers/meta/v1/responses?alt=sse", schemas.OpenAI},
		{"/projects/p/locations/us-central1/publishers/google/models/gemini-2.5-pro:generateContent", schemas.Gemini},
		{"/models/gemini-2.5-flash:streamGenerateContent", schemas.Gemini},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := PassthroughWireFormat(tt.path); got != tt.want {
				t.Fatalf("PassthroughWireFormat(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

// Vertex streams Gemini 3 function call arguments only on streaming requests whose tools are all
// function declarations, and the streamed pieces reach the client as argument deltas.
func TestVertexGeminiStreamFunctionCallArguments(t *testing.T) {
	const streamedCall = "data: " + `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"search","id":"c1","willContinue":true}}]}}],"modelVersion":"gemini-3.8-flash"}` + "\n\n" +
		"data: " + `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":"light","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.8-flash"}` + "\n\n" +
		"data: " + `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":"house"}],"willContinue":true}}]}}],"modelVersion":"gemini-3.8-flash"}` + "\n\n" +
		"data: " + `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]}}],"modelVersion":"gemini-3.8-flash"}` + "\n\n" +
		"data: " + `{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":3,"totalTokenCount":6},"modelVersion":"gemini-3.8-flash"}` + "\n\n"
	const unaryCall = `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"search","id":"c1","args":{"q":"lighthouse"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":3,"totalTokenCount":6}}`
	const wholeCall = "data: " + unaryCall + "\n\n"
	const textOnly = "data: " + `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}` + "\n\n"
	var mu sync.Mutex
	var bodies []string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			// Like Vertex: pieces only when the flag is set, otherwise the call whole, and no call
			// at all without tools or under mode NONE.
			w.Header().Set("Content-Type", "text/event-stream")
			switch {
			case gjson.GetBytes(body, "toolConfig.functionCallingConfig.streamFunctionCallArguments").Bool():
				_, _ = w.Write([]byte(streamedCall))
			case gjson.GetBytes(body, "tools").Exists() && gjson.GetBytes(body, "toolConfig.functionCallingConfig.mode").String() != "NONE":
				_, _ = w.Write([]byte(wholeCall))
			default:
				_, _ = w.Write([]byte(textOnly))
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(unaryCall))
	}))
	defer upstream.Close()

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}
	for _, client := range []*fasthttp.Client{provider.client, provider.streamingClient} {
		client.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", upstream.Listener.Addr().String()) }
		client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
	}
	key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("proj"),
		Region:          *schemas.NewSecretVar("global"),
		AuthCredentials: *schemas.NewSecretVar("test-credentials"),
	}}
	provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	noHooks := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}
	newCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	// collect drains a stream and assembles the call's arguments from its deltas, counting them,
	// and the reply's text.
	var deltas int
	var text strings.Builder
	collect := func(stream chan *schemas.BifrostStreamChunk, bifrostErr *schemas.BifrostError) (string, error) {
		if bifrostErr != nil {
			return "", errors.New(bifrostErr.GetErrorString())
		}
		var args strings.Builder
		for {
			select {
			case chunk, ok := <-stream:
				if !ok {
					return args.String(), nil
				}
				if chunk.BifrostError != nil {
					return "", errors.New(chunk.BifrostError.GetErrorString())
				}
				if chunk.BifrostChatResponse != nil {
					for _, choice := range chunk.BifrostChatResponse.Choices {
						if choice.ChatStreamResponseChoice != nil {
							if content := choice.ChatStreamResponseChoice.Delta.Content; content != nil {
								text.WriteString(*content)
							}
							for _, tc := range choice.ChatStreamResponseChoice.Delta.ToolCalls {
								if tc.Function.Arguments != "" {
									deltas++
								}
								args.WriteString(tc.Function.Arguments)
							}
						}
					}
				}
				if ev := chunk.BifrostResponsesStreamResponse; ev != nil && ev.Type == schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta {
					if *ev.Delta != "" {
						deltas++
					}
					args.WriteString(*ev.Delta)
				}
				if ev := chunk.BifrostResponsesStreamResponse; ev != nil && ev.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta && ev.Delta != nil {
					text.WriteString(*ev.Delta)
				}
			case <-time.After(5 * time.Second):
				return "", errors.New("stream did not finish")
			}
		}
	}
	// bothTools checks that the one upstream request kept the function next to googleSearch.
	bothTools := func(args string, err error) (string, error) {
		if err != nil {
			return "", err
		}
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 1 {
			return "", fmt.Errorf("upstream requests = %d, want 1", len(bodies))
		}
		if fd, gs := gjson.Get(bodies[0], "tools.#.functionDeclarations.#.name").Raw, gjson.Get(bodies[0], "tools.#.googleSearch").Raw; fd != `[["search"]]` || gs != `[{}]` {
			return "", fmt.Errorf("upstream tools = %s, want the function and googleSearch", gjson.Get(bodies[0], "tools").Raw)
		}
		return args, nil
	}
	chatTool := []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "search"}}}
	chat := func(model string, params *schemas.ChatParameters) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.Vertex,
			Model:    model,
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
			Params:   params,
		}
	}
	functionTool := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: new("search"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}}
	responses := func(tools ...schemas.ResponsesTool) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.Vertex,
			Model:    "gemini-3.8-flash",
			Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
			Params:   &schemas.ResponsesParameters{Tools: tools},
		}
	}
	// genai converts a /genai body the way the route does, recording the client's choice.
	genai := func(body string) (*schemas.BifrostContext, *schemas.BifrostResponsesRequest, error) {
		var in gemini.GeminiGenerationRequest
		if err := in.UnmarshalJSON([]byte(body)); err != nil {
			return nil, nil, fmt.Errorf("genai body: %w", err)
		}
		ctx := newCtx()
		gemini.RecordStreamFunctionCallArguments(ctx, &in)
		return ctx, in.ToBifrostResponsesRequest(ctx), nil
	}
	// anthropicStream converts a /anthropic body with the given tools array the way the route does.
	anthropicStream := func(tools string) func() (string, error) {
		return func() (string, error) {
			var in anthropic.AnthropicMessageRequest
			body := `{"model":"vertex/gemini-3.8-flash","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"tools":` + tools + `}`
			if err := json.Unmarshal([]byte(body), &in); err != nil {
				return "", fmt.Errorf("anthropic body: %w", err)
			}
			ctx := newCtx()
			return collect(provider.ResponsesStream(ctx, noHooks, nil, key, in.ToBifrostResponsesRequest(ctx)))
		}
	}
	eagerChatTool := func(name string, eager *bool) schemas.ChatTool {
		return schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: name}, EagerInputStreaming: eager}
	}
	const genaiBody = `{"model":"vertex/gemini-3.8-flash","contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"search"}]}]`
	genaiStream := func(rest string) func() (string, error) {
		return func() (string, error) {
			ctx, req, err := genai(genaiBody + rest + "}")
			if err != nil {
				return "", err
			}
			return collect(provider.ResponsesStream(ctx, noHooks, nil, key, req))
		}
	}

	for _, tc := range []struct {
		name     string
		call     func() (string, error)
		wantFlag bool
		wantArgs string
	}{
		{"/v1/chat/completions stream", func() (string, error) {
			return collect(provider.ChatCompletionStream(newCtx(), noHooks, nil, key, chat("gemini-3.8-flash", &schemas.ChatParameters{Tools: chatTool})))
		}, true, `{"q":"lighthouse"}`},
		{"/v1/responses stream", func() (string, error) {
			return collect(provider.ResponsesStream(newCtx(), noHooks, nil, key, responses(functionTool)))
		}, true, `{"q":"lighthouse"}`},
		{"/v1/chat/completions stream, every tool eager_input_streaming false", func() (string, error) {
			params := &schemas.ChatParameters{Tools: []schemas.ChatTool{eagerChatTool("search", new(false)), eagerChatTool("lookup", new(false))}}
			return collect(provider.ChatCompletionStream(newCtx(), noHooks, nil, key, chat("gemini-3.8-flash", params)))
		}, false, `{"q":"lighthouse"}`},
		{"/v1/chat/completions stream, one tool eager_input_streaming false and one unset", func() (string, error) {
			params := &schemas.ChatParameters{Tools: []schemas.ChatTool{eagerChatTool("search", new(false)), eagerChatTool("lookup", nil)}}
			return collect(provider.ChatCompletionStream(newCtx(), noHooks, nil, key, chat("gemini-3.8-flash", params)))
		}, true, `{"q":"lighthouse"}`},
		{"/v1/chat/completions stream, one tool eager_input_streaming false and one true", func() (string, error) {
			params := &schemas.ChatParameters{Tools: []schemas.ChatTool{eagerChatTool("search", new(false)), eagerChatTool("lookup", new(true))}}
			return collect(provider.ChatCompletionStream(newCtx(), noHooks, nil, key, chat("gemini-3.8-flash", params)))
		}, true, `{"q":"lighthouse"}`},
		{"/v1/responses stream, eager_input_streaming false", func() (string, error) {
			tool := functionTool
			tool.EagerInputStreaming = new(false)
			return collect(provider.ResponsesStream(newCtx(), noHooks, nil, key, responses(tool)))
		}, false, `{"q":"lighthouse"}`},
		{"/anthropic stream, eager_input_streaming false", anthropicStream(`[{"name":"search","input_schema":{"type":"object"},"eager_input_streaming":false}]`), false, `{"q":"lighthouse"}`},
		{"/anthropic stream, eager_input_streaming unset", anthropicStream(`[{"name":"search","input_schema":{"type":"object"}}]`), true, `{"q":"lighthouse"}`},
		{"/anthropic stream, schema-free tool with eager_input_streaming false", anthropicStream(`[{"name":"search","eager_input_streaming":false}]`), false, `{"q":"lighthouse"}`},
		{"/anthropic stream, eager_input_streaming false and a schema-free tool unset", anthropicStream(`[{"name":"search","input_schema":{"type":"object"},"eager_input_streaming":false},{"name":"lookup"}]`), true, `{"q":"lighthouse"}`},
		{"/genai stream, client did not ask", genaiStream(""), false, `{"q":"lighthouse"}`},
		{"/genai stream, client asked", genaiStream(`,"toolConfig":{"functionCallingConfig":{"streamFunctionCallArguments":true}}`), true, `{"q":"lighthouse"}`},
		{"/genai stream, client asked in snake_case", genaiStream(`,"tool_config":{"function_calling_config":{"stream_function_call_arguments":true}}`), true, `{"q":"lighthouse"}`},
		{"/genai stream, client said false", genaiStream(`,"toolConfig":{"functionCallingConfig":{"streamFunctionCallArguments":false}}`), false, `{"q":"lighthouse"}`},
		{"/genai stream, client asked next to googleSearch", func() (string, error) {
			ctx, req, err := genai(`{"model":"vertex/gemini-3.8-flash","contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"search"}]},{"googleSearch":{}}],"toolConfig":{"functionCallingConfig":{"streamFunctionCallArguments":true}}}`)
			if err != nil {
				return "", err
			}
			return bothTools(collect(provider.ResponsesStream(ctx, noHooks, nil, key, req)))
		}, false, `{"q":"lighthouse"}`},
		{"/genai unary, client asked", func() (string, error) {
			ctx, req, err := genai(genaiBody + `,"toolConfig":{"functionCallingConfig":{"streamFunctionCallArguments":true}}}`)
			if err != nil {
				return "", err
			}
			resp, bifrostErr := provider.Responses(ctx, key, req)
			if bifrostErr != nil {
				return "", errors.New(bifrostErr.GetErrorString())
			}
			for _, item := range resp.Output {
				if item.ResponsesToolMessage != nil && item.Arguments != nil {
					return *item.Arguments, nil
				}
			}
			return "", nil
		}, false, `{"q":"lighthouse"}`},
		{"/v1/responses stream next to web_search", func() (string, error) {
			return bothTools(collect(provider.ResponsesStream(newCtx(), noHooks, nil, key, responses(functionTool, schemas.ResponsesTool{Type: schemas.ResponsesToolTypeWebSearch}))))
		}, false, `{"q":"lighthouse"}`},
		{"/v1/chat/completions stream with tool_choice none", func() (string, error) {
			params := &schemas.ChatParameters{Tools: chatTool, ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: new(string(schemas.ChatToolChoiceTypeNone))}}
			return collect(provider.ChatCompletionStream(newCtx(), noHooks, nil, key, chat("gemini-3.8-flash", params)))
		}, false, ""},
		{"/v1/chat/completions stream on Gemini 2.5", func() (string, error) {
			return collect(provider.ChatCompletionStream(newCtx(), noHooks, nil, key, chat("gemini-2.5-flash", &schemas.ChatParameters{Tools: chatTool})))
		}, false, `{"q":"lighthouse"}`},
		{"/v1/chat/completions stream without tools", func() (string, error) {
			return collect(provider.ChatCompletionStream(newCtx(), noHooks, nil, key, chat("gemini-3.8-flash", nil)))
		}, false, ""},
		{"/v1/chat/completions unary", func() (string, error) {
			resp, bifrostErr := provider.ChatCompletion(newCtx(), key, chat("gemini-3.8-flash", &schemas.ChatParameters{Tools: chatTool}))
			if bifrostErr != nil {
				return "", errors.New(bifrostErr.GetErrorString())
			}
			return resp.Choices[0].Message.ToolCalls[0].Function.Arguments, nil
		}, false, `{"q":"lighthouse"}`},
		{"/v1/responses unary", func() (string, error) {
			resp, bifrostErr := provider.Responses(newCtx(), key, responses(functionTool))
			if bifrostErr != nil {
				return "", errors.New(bifrostErr.GetErrorString())
			}
			for _, item := range resp.Output {
				if item.ResponsesToolMessage != nil && item.Arguments != nil {
					return *item.Arguments, nil
				}
			}
			return "", nil
		}, false, `{"q":"lighthouse"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			bodies = nil
			mu.Unlock()
			deltas = 0
			text.Reset()
			args, err := tc.call()
			if err != nil {
				t.Fatalf("call failed: %v", err)
			}
			mu.Lock()
			got := bodies
			mu.Unlock()
			if len(got) != 1 {
				t.Fatalf("upstream requests = %d, want 1", len(got))
			}
			flag := gjson.Get(got[0], "toolConfig.functionCallingConfig.streamFunctionCallArguments")
			if tc.wantFlag != flag.Exists() || (flag.Exists() && flag.Raw != "true") {
				t.Fatalf("streamFunctionCallArguments = %q, want present=%v; body %s", flag.Raw, tc.wantFlag, got[0])
			}
			if args != tc.wantArgs {
				t.Fatalf("arguments = %q, want %q", args, tc.wantArgs)
			}
			if tc.wantFlag && deltas < 2 {
				t.Fatalf("argument deltas = %d, want the pieces as separate deltas", deltas)
			}
			if tc.wantArgs == "" && text.String() != "hi" {
				t.Fatalf("text = %q, want the reply's text %q", text.String(), "hi")
			}
		})
	}
}

// Session routing sends prompt_cache_key as session_id only from a Vertex key that opts in, only on
// Gemini generateContent calls, and never over a session ID the caller passes through itself.
func TestVertexSessionRoutingSendsPromptCacheKey(t *testing.T) {
	const geminiResponse = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`
	const anthropicResponse = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	type sent struct{ path, body string }
	var mu sync.Mutex
	var requests []sent
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, sent{r.URL.Path, string(body)})
		mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, ":streamGenerateContent"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + geminiResponse + "\n\n"))
		case strings.HasSuffix(r.URL.Path, ":countTokens"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"totalTokens":3}`))
		case strings.Contains(r.URL.Path, "/publishers/anthropic/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(anthropicResponse))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(geminiResponse))
		}
	}))
	defer upstream.Close()

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}
	for _, client := range []*fasthttp.Client{provider.client, provider.streamingClient} {
		client.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", upstream.Listener.Addr().String()) }
		client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
	}
	keyWith := func(sessionRouting bool) schemas.Key {
		key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID:         *schemas.NewSecretVar("proj"),
			Region:            *schemas.NewSecretVar("global"),
			AuthCredentials:   *schemas.NewSecretVar("test-credentials"),
			UseSessionRouting: sessionRouting,
		}}
		provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
		return key
	}
	on, off := keyWith(true), keyWith(false)
	noHooks := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}
	drain := func(stream chan *schemas.BifrostStreamChunk, bifrostErr *schemas.BifrostError) *schemas.BifrostError {
		if bifrostErr != nil {
			return bifrostErr
		}
		for {
			select {
			case _, ok := <-stream:
				if !ok {
					return nil
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stream did not finish")
			}
		}
	}
	newCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	chat := func(model string, params *schemas.ChatParameters) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.Vertex,
			Model:    model,
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
			Params:   params,
		}
	}
	responses := func(model string, params *schemas.ResponsesParameters) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.Vertex,
			Model:    model,
			Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
			Params:   params,
		}
	}
	genai := func(body string) *schemas.BifrostResponsesRequest {
		var in gemini.GeminiGenerationRequest
		if err := in.UnmarshalJSON([]byte(body)); err != nil {
			t.Fatalf("genai body: %v", err)
		}
		return in.ToBifrostResponsesRequest(newCtx())
	}
	chatKey := &schemas.ChatParameters{PromptCacheKey: new("prefix-1")}
	responsesKey := &schemas.ResponsesParameters{PromptCacheKey: new("prefix-1")}
	anthropicIngress := (&anthropic.AnthropicMessageRequest{
		Model:     "vertex/gemini-3.8-flash",
		MaxTokens: 16,
		Messages:  []anthropic.AnthropicMessage{{Role: "user", Content: anthropic.AnthropicContent{ContentStr: new("hi")}}},
		Metadata:  &anthropic.AnthropicMetaData{UserID: new("user-1")},
	}).ToBifrostResponsesRequest(newCtx())
	passthroughCtx := newCtx()
	passthroughCtx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

	for _, tc := range []struct {
		name          string
		call          func() *schemas.BifrostError
		wantPath      string
		wantSessionID string // raw JSON of session_id; "" means absent
	}{
		{"/v1/chat/completions", func() *schemas.BifrostError {
			_, e := provider.ChatCompletion(newCtx(), on, chat("gemini-3.8-flash", chatKey))
			return e
		}, ":generateContent", `"prefix-1"`},
		{"/v1/chat/completions stream", func() *schemas.BifrostError {
			return drain(provider.ChatCompletionStream(newCtx(), noHooks, nil, on, chat("gemini-3.8-flash", chatKey)))
		}, ":streamGenerateContent", `"prefix-1"`},
		{"/v1/responses", func() *schemas.BifrostError {
			_, e := provider.Responses(newCtx(), on, responses("gemini-3.8-flash", responsesKey))
			return e
		}, ":generateContent", `"prefix-1"`},
		{"/v1/responses stream", func() *schemas.BifrostError {
			return drain(provider.ResponsesStream(newCtx(), noHooks, nil, on, responses("gemini-3.8-flash", responsesKey)))
		}, ":streamGenerateContent", `"prefix-1"`},
		{"/anthropic metadata.user_id", func() *schemas.BifrostError {
			_, e := provider.Responses(newCtx(), on, anthropicIngress)
			return e
		}, ":generateContent", `"user-1"`},
		{"/genai session_id", func() *schemas.BifrostError {
			_, e := provider.Responses(newCtx(), on, genai(`{"model":"vertex/gemini-3.8-flash","contents":[{"role":"user","parts":[{"text":"hi"}]}],"session_id":"prefix-g"}`))
			return e
		}, ":generateContent", `"prefix-g"`},
		{"/genai numeric session_id is sent as a string", func() *schemas.BifrostError {
			_, e := provider.Responses(newCtx(), on, genai(`{"model":"vertex/gemini-3.8-flash","contents":[{"role":"user","parts":[{"text":"hi"}]}],"session_id":12345}`))
			return e
		}, ":generateContent", `"12345"`},
		{"key without session routing", func() *schemas.BifrostError {
			_, e := provider.ChatCompletion(newCtx(), off, chat("gemini-3.8-flash", chatKey))
			return e
		}, ":generateContent", ""},
		{"empty prompt_cache_key", func() *schemas.BifrostError {
			_, e := provider.ChatCompletion(newCtx(), on, chat("gemini-3.8-flash", &schemas.ChatParameters{PromptCacheKey: new("")}))
			return e
		}, ":generateContent", ""},
		{"count tokens rejects session_id, so it never gets one", func() *schemas.BifrostError {
			_, e := provider.CountTokens(newCtx(), on, responses("gemini-3.8-flash", responsesKey))
			return e
		}, ":countTokens", ""},
		{"Claude on Vertex", func() *schemas.BifrostError {
			_, e := provider.Responses(newCtx(), on, responses("claude-sonnet-4-6", responsesKey))
			return e
		}, ":rawPredict", ""},
		{"caller session_id passed through wins", func() *schemas.BifrostError {
			params := &schemas.ChatParameters{PromptCacheKey: new("prefix-1"), ExtraParams: map[string]interface{}{"session_id": "caller"}}
			_, e := provider.ChatCompletion(passthroughCtx, on, chat("gemini-3.8-flash", params))
			return e
		}, ":generateContent", `"caller"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			requests = nil
			mu.Unlock()
			if bifrostErr := tc.call(); bifrostErr != nil {
				t.Fatalf("call failed: %s", bifrostErr.GetErrorString())
			}
			mu.Lock()
			got := requests
			mu.Unlock()
			if len(got) != 1 || !strings.HasSuffix(got[0].path, tc.wantPath) {
				t.Fatalf("upstream requests = %+v, want one to *%s", got, tc.wantPath)
			}
			if raw := gjson.Get(got[0].body, "session_id").Raw; raw != tc.wantSessionID {
				t.Fatalf("session_id = %s, want %s; body %s", raw, tc.wantSessionID, got[0].body)
			}
			if gjson.Get(got[0].body, "sessionId").Exists() {
				t.Fatalf("camelCase sessionId sent; body %s", got[0].body)
			}
		})
	}
}

// TestVertexNativeStructuredOutputKey pins use_native_structured_output on the wire: a Claude 4.5+
// response format goes out as output_config.format on every Claude route when the key opts in, and as
// the forced bf_so_* tool otherwise. Older Claude models and count tokens keep the tool either way.
func TestVertexNativeStructuredOutputKey(t *testing.T) {
	const message = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"{\"n\":3}"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	const stream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"{}\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	type sent struct{ path, body string }
	var mu sync.Mutex
	var requests []sent
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, sent{r.URL.Path, string(body)})
		mu.Unlock()
		native := gjson.GetBytes(body, "output_config.format").Exists()
		switch {
		case native && strings.Contains(r.URL.Path, "schema-reject"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"output_config.format.schema: Schemas contains too many optional parameters (25), which would make grammar compilation inefficient. Reduce the number of optional parameters in your tool schemas (limit: 24)."}}`))
		case native && strings.Contains(r.URL.Path, "policy-denied"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Feature structured_outputs is not allowed by the organization policy constraint vertexai.allowedPartnerModelFeatures.","status":"FAILED_PRECONDITION"}}`))
		case strings.HasSuffix(r.URL.Path, ":streamRawPredict"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(stream))
		case strings.Contains(r.URL.Path, "/count-tokens:"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"input_tokens":3}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(message))
		}
	}))
	defer upstream.Close()

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}
	for _, client := range []*fasthttp.Client{provider.client, provider.streamingClient} {
		client.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", upstream.Listener.Addr().String()) }
		client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
	}
	keyWith := func(native bool) schemas.Key {
		key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID:                 *schemas.NewSecretVar("proj"),
			Region:                    *schemas.NewSecretVar("global"),
			AuthCredentials:           *schemas.NewSecretVar("test-credentials"),
			UseNativeStructuredOutput: native,
		}}
		provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
		return key
	}
	on, off := keyWith(true), keyWith(false)
	noHooks := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}
	drain := func(stream chan *schemas.BifrostStreamChunk, bifrostErr *schemas.BifrostError) *schemas.BifrostError {
		if bifrostErr != nil {
			return bifrostErr
		}
		for {
			select {
			case _, ok := <-stream:
				if !ok {
					return nil
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stream did not finish")
			}
		}
	}
	newCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	var responseFormat interface{} = json.RawMessage(`{"type":"json_schema","json_schema":{"name":"r","strict":true,"schema":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}}}`)
	chat := func(model string) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.Vertex,
			Model:    model,
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
			Params:   &schemas.ChatParameters{ResponseFormat: &responseFormat},
		}
	}
	responses := func(model string) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.Vertex,
			Model:    model,
			Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
			Params: &schemas.ResponsesParameters{Text: &schemas.ResponsesTextConfig{Format: &schemas.ResponsesTextConfigFormat{
				Type: "json_schema",
				Name: new("r"),
				JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
					Type:       new("object"),
					Properties: schemas.OrderedMapFromMap(map[string]any{"n": map[string]any{"type": "integer"}}),
					Required:   []string{"n"},
				},
			}}},
		}
	}

	var anthropicIngress anthropic.AnthropicMessageRequest
	if err := json.Unmarshal([]byte(`{"model":"vertex/claude-sonnet-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}}}}`), &anthropicIngress); err != nil {
		t.Fatalf("anthropic body: %v", err)
	}
	fromAnthropic := func() *schemas.BifrostResponsesRequest {
		req := anthropicIngress.ToBifrostResponsesRequest(newCtx())
		req.Provider, req.Model = schemas.Vertex, "claude-sonnet-5-5"
		return req
	}

	for _, tc := range []struct {
		name       string
		call       func() *schemas.BifrostError
		wantPath   string
		wantNative bool
	}{
		{"/v1/chat/completions", func() *schemas.BifrostError {
			_, e := provider.ChatCompletion(newCtx(), on, chat("claude-sonnet-5-5"))
			return e
		}, ":rawPredict", true},
		{"/v1/chat/completions stream", func() *schemas.BifrostError {
			return drain(provider.ChatCompletionStream(newCtx(), noHooks, nil, on, chat("claude-sonnet-5-5")))
		}, ":streamRawPredict", true},
		{"/v1/responses", func() *schemas.BifrostError {
			_, e := provider.Responses(newCtx(), on, responses("claude-sonnet-5-5"))
			return e
		}, ":rawPredict", true},
		{"/v1/responses stream", func() *schemas.BifrostError {
			return drain(provider.ResponsesStream(newCtx(), noHooks, nil, on, responses("claude-sonnet-5-5")))
		}, ":streamRawPredict", true},
		{"/anthropic/v1/messages output_config.format", func() *schemas.BifrostError {
			_, e := provider.Responses(newCtx(), on, fromAnthropic())
			return e
		}, ":rawPredict", true},
		{"key without the flag keeps the tool", func() *schemas.BifrostError {
			_, e := provider.ChatCompletion(newCtx(), off, chat("claude-sonnet-4-5"))
			return e
		}, ":rawPredict", false},
		{"key without the flag keeps the tool on responses", func() *schemas.BifrostError {
			_, e := provider.Responses(newCtx(), off, responses("claude-sonnet-4-5"))
			return e
		}, ":rawPredict", false},
		{"Claude before 4.5 keeps the tool", func() *schemas.BifrostError {
			_, e := provider.ChatCompletion(newCtx(), on, chat("claude-opus-4-1"))
			return e
		}, ":rawPredict", false},
		{"count tokens keeps the tool", func() *schemas.BifrostError {
			_, e := provider.CountTokens(newCtx(), on, responses("claude-sonnet-5-5"))
			return e
		}, "/count-tokens:rawPredict", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			requests = nil
			mu.Unlock()
			if bifrostErr := tc.call(); bifrostErr != nil {
				t.Fatalf("call failed: %s", bifrostErr.GetErrorString())
			}
			mu.Lock()
			got := requests
			mu.Unlock()
			if len(got) != 1 || !strings.HasSuffix(got[0].path, tc.wantPath) {
				t.Fatalf("upstream requests = %+v, want one to *%s", got, tc.wantPath)
			}
			body := got[0].body
			format := gjson.Get(body, "output_config.format")
			soTool := gjson.Get(body, `tools.#(name=="bf_so_r")`)
			if tc.wantNative {
				if format.Get("type").String() != "json_schema" || !format.Get("schema.properties.n").Exists() {
					t.Fatalf("output_config.format = %s, want the json_schema; body %s", format.Raw, body)
				}
				if soTool.Exists() || gjson.Get(body, "tool_choice").Exists() {
					t.Fatalf("native request still carries the synthetic tool; body %s", body)
				}
				return
			}
			if format.Exists() {
				t.Fatalf("output_config.format sent without the opt-in; body %s", body)
			}
			if !soTool.Exists() {
				t.Fatalf("bf_so_r tool missing; body %s", body)
			}
		})
	}

	// A schema Claude will not compile natively is marked so core re-sends it once as the tool, which the
	// upstream accepts; an org policy that denies the feature is returned as-is.
	for _, tc := range []struct {
		name     string
		call     func(ctx *schemas.BifrostContext, model string) *schemas.BifrostError
		model    string
		wantMark bool
	}{
		{"/v1/chat/completions schema rejection", func(ctx *schemas.BifrostContext, model string) *schemas.BifrostError {
			_, e := provider.ChatCompletion(ctx, on, chat(model))
			return e
		}, "claude-sonnet-4-5-schema-reject", true},
		{"/v1/chat/completions stream schema rejection", func(ctx *schemas.BifrostContext, model string) *schemas.BifrostError {
			return drain(provider.ChatCompletionStream(ctx, noHooks, nil, on, chat(model)))
		}, "claude-sonnet-4-5-schema-reject", true},
		{"/v1/responses schema rejection", func(ctx *schemas.BifrostContext, model string) *schemas.BifrostError {
			_, e := provider.Responses(ctx, on, responses(model))
			return e
		}, "claude-sonnet-4-5-schema-reject", true},
		{"/v1/responses stream schema rejection", func(ctx *schemas.BifrostContext, model string) *schemas.BifrostError {
			return drain(provider.ResponsesStream(ctx, noHooks, nil, on, responses(model)))
		}, "claude-sonnet-4-5-schema-reject", true},
		{"org policy denial is not retried", func(ctx *schemas.BifrostContext, model string) *schemas.BifrostError {
			_, e := provider.ChatCompletion(ctx, on, chat(model))
			return e
		}, "claude-sonnet-4-5-policy-denied", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newCtx()
			bifrostErr := tc.call(ctx, tc.model)
			if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusBadRequest {
				t.Fatalf("want the upstream 400, got %+v", bifrostErr)
			}
			mark := ctx.Value(schemas.BifrostContextKeyStructuredOutputGrammarRetry)
			if (mark == schemas.StructuredOutputGrammarRejected) != tc.wantMark {
				t.Fatalf("grammar retry mark = %v, want marked=%v", mark, tc.wantMark)
			}
			if !tc.wantMark {
				return
			}
			// Core's one re-send: the same request with the schema as the synthetic tool.
			ctx.SetValue(schemas.BifrostContextKeyStructuredOutputGrammarRetry, schemas.StructuredOutputForceTool)
			mu.Lock()
			requests = nil
			mu.Unlock()
			if bifrostErr := tc.call(ctx, tc.model); bifrostErr != nil {
				t.Fatalf("re-send failed: %s", bifrostErr.GetErrorString())
			}
			mu.Lock()
			got := requests
			mu.Unlock()
			if len(got) != 1 || gjson.Get(got[0].body, "output_config.format").Exists() || !gjson.Get(got[0].body, `tools.#(name=="bf_so_r")`).Exists() {
				t.Fatalf("re-send body = %+v, want the bf_so_r tool and no output_config.format", got)
			}
		})
	}
}

func BenchmarkApplyVertexSessionRouting(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	promptCacheKey := new("prefix-1")
	for _, bc := range []struct {
		name string
		key  schemas.Key
	}{
		{"no vertex config", schemas.Key{}},
		{"off", schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{}}},
		{"on", schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{UseSessionRouting: true}}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			var req gemini.GeminiGenerationRequest
			b.ReportAllocs()
			for b.Loop() {
				req.SessionID = nil
				applyVertexSessionRouting(ctx, bc.key, "gemini-3.8-flash", promptCacheKey, &req)
			}
		})
	}
}

// Vertex enables betas from the anthropic-beta header only: the anthropic_beta body field is
// ignored and 400s on values it does not list (inline-tools-2026-09-15), verified live 2026-11-11.
func TestVertexSendsBetasAsHeader(t *testing.T) {
	const anthropicResponse = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	var mu sync.Mutex
	var betaHeader, body string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		betaHeader, body = r.Header.Get("anthropic-beta"), string(raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "count-tokens") {
			_, _ = w.Write([]byte(`{"input_tokens":1}`))
			return
		}
		_, _ = w.Write([]byte(anthropicResponse))
	}))
	defer upstream.Close()

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}
	for _, client := range []*fasthttp.Client{provider.client, provider.streamingClient} {
		client.Dial = func(string) (net.Conn, error) { return net.Dial("tcp", upstream.Listener.Addr().String()) }
		client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
	}
	key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("proj"),
		Region:          *schemas.NewSecretVar("global"),
		AuthCredentials: *schemas.NewSecretVar("test-credentials"),
	}}
	provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))

	assertWire := func(t *testing.T, want string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if betaHeader != want {
			t.Errorf("anthropic-beta header = %q, want %q (body: %s)", betaHeader, want, body)
		}
		if gjson.Get(body, "anthropic_beta").Exists() {
			t.Errorf("anthropic_beta must not be in the Vertex body: %s", body)
		}
	}

	for _, tc := range []struct {
		name    string
		display string
		want    string
	}{
		{"chat updates sends the beta", "updates", anthropic.AnthropicThinkingDisplayUpdatesBetaHeader},
		{"chat summarized needs no beta", "summarized", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostChatRequest{
				Provider: schemas.Vertex,
				Model:    "claude-opus-5-5",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
				Params:   &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: new("high"), Display: new(tc.display)}},
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if _, bifrostErr := provider.ChatCompletion(ctx, key, req); bifrostErr != nil {
				t.Fatalf("ChatCompletion: %s", bifrostErr.GetErrorString())
			}
			assertWire(t, tc.want)
		})
	}

	t.Run("count tokens sends the beta", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"anthropic-beta": {anthropic.AnthropicMidConversationToolChangesBetaHeader}})
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Vertex,
			Model:    "claude-opus-5-5",
			Input:    []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
		}
		if _, bifrostErr := provider.CountTokens(ctx, key, req); bifrostErr != nil {
			t.Fatalf("CountTokens: %s", bifrostErr.GetErrorString())
		}
		assertWire(t, anthropic.AnthropicMidConversationToolChangesBetaHeader)
	})
}

// vertexModelGarden serves ids as the google publisher's catalog and answers 404 for the
// other publishers, the way a region without their models does. It counts every request.
func vertexModelGarden(hits *atomic.Int32, ids ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v1beta1/publishers/google/models" {
			http.NotFound(w, r)
			return
		}
		models := make([]map[string]string, 0, len(ids))
		for _, id := range ids {
			models = append(models, map[string]string{"name": "publishers/google/models/" + id, "versionId": "default"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"publisherModels": models})
	})
}

// listedVertexModels lists key's models and maps each listed id to its alias, "" when it has none.
func listedVertexModels(t *testing.T, provider *VertexProvider, key schemas.Key) map[string]string {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, bifrostErr := provider.listModelsByKey(ctx, key, &schemas.BifrostListModelsRequest{Provider: schemas.Vertex})
	if bifrostErr != nil {
		t.Fatalf("listModelsByKey: %s", bifrostErr.GetErrorString())
	}
	got := make(map[string]string, len(resp.Data))
	for _, m := range resp.Data {
		if _, dup := got[m.ID]; dup {
			t.Fatalf("%s is listed twice", m.ID)
		}
		alias := ""
		if m.Alias != nil {
			alias = *m.Alias
		}
		got[m.ID] = alias
	}
	return got
}

// A key that can mint an OAuth token lists the Model Garden catalog through its allowlist and
// adds its deployments, so "*" and regex: entries reach catalog models. It used to list only its
// configuration whenever it had a deployment or an allowlist other than "*".
func TestVertexListModelsOAuthKeyListsModelGarden(t *testing.T) {
	catalog := []string{"gemini-2.5-flash", "gemini-3.1-flash-image", "text-embedding-005"}
	for _, tc := range []struct {
		name        string
		models      schemas.WhiteList
		deployments schemas.KeyAliases
		want        map[string]string
	}{
		{
			name:   "regex allowlist",
			models: schemas.WhiteList{"regex:^gemini-.*$"},
			want:   map[string]string{"vertex/gemini-2.5-flash": "", "vertex/gemini-3.1-flash-image": ""},
		},
		{
			name:        "all models with a deployment",
			models:      schemas.WhiteList{"*"},
			deployments: schemas.KeyAliases{"gemini-3.1-flash-image-lite": {ModelID: "gemini-3.1-flash-image-lite"}},
			want: map[string]string{
				"vertex/gemini-2.5-flash":            "",
				"vertex/gemini-3.1-flash-image":      "",
				"vertex/text-embedding-005":          "",
				"vertex/gemini-3.1-flash-image-lite": "gemini-3.1-flash-image-lite",
			},
		},
		{
			name:        "regex allowlist with custom endpoint deployments",
			models:      schemas.WhiteList{"regex:^gemini-.*$"},
			deployments: schemas.KeyAliases{"gemini-tuned": {ModelID: "1234567890"}, "tuned": {ModelID: "9876543210"}},
			want: map[string]string{
				"vertex/gemini-2.5-flash":       "",
				"vertex/gemini-3.1-flash-image": "",
				"vertex/gemini-tuned":           "1234567890",
			},
		},
		{
			name:   "exact allowlist",
			models: schemas.WhiteList{"gemini-2.5-flash", "gemini-preview-only"},
			want:   map[string]string{"vertex/gemini-2.5-flash": "", "vertex/gemini-preview-only": ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			provider, key := vertexOpenAIEndpointTestProvider(t, vertexModelGarden(&hits, catalog...))
			key.Models = tc.models
			key.Aliases = tc.deployments
			if got := listedVertexModels(t, provider, key); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("listed %v, want %v", got, tc.want)
			}
			if hits.Load() == 0 {
				t.Error("Model Garden was never called")
			}
		})
	}
}

// A us/eu key lists Model Garden on its rep host, the one its inference uses, so an org policy
// that allows only that endpoint (constraints/gcp.restrictEndpointUsage) does not fail listing.
func TestVertexListModelsMultiRegionUsesRepHost(t *testing.T) {
	for _, region := range []string{"us", "eu"} {
		t.Run(region, func(t *testing.T) {
			var mu sync.Mutex
			var hosts []string
			var hits atomic.Int32
			garden := vertexModelGarden(&hits, "gemini-2.5-flash")
			provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				hosts = append(hosts, r.Host)
				mu.Unlock()
				garden.ServeHTTP(w, r)
			}))
			key.VertexKeyConfig.Region = *schemas.NewSecretVar(region)
			key.Models = schemas.WhiteList{"*"}
			listedVertexModels(t, provider, key)
			want := "aiplatform." + region + ".rep.googleapis.com"
			if len(hosts) == 0 {
				t.Fatal("Model Garden was never called")
			}
			for _, h := range hosts {
				if h != want {
					t.Errorf("listed on host %q, want %q", h, want)
				}
			}
		})
	}
}

// Credentials with no project of their own, such as a gcloud user login, are refused on the
// project-less Model Garden list until the request names a quota project. The key's project is
// sent only after that 403, so a key that lists today sends exactly what it did.
func TestVertexListModelsQuotaProjectHeader(t *testing.T) {
	for _, tc := range []struct {
		name         string
		needsQuota   bool // the server refuses requests without X-Goog-User-Project
		projectID    string
		wantErr      bool
		wantRequests []string // publisher=X-Goog-User-Project of each request, in order
	}{
		{
			name:         "listing works without it",
			projectID:    "project-123",
			wantRequests: []string{"google=", "anthropic=", "mistralai="},
		},
		{
			name:         "retried with it after a 403",
			needsQuota:   true,
			projectID:    "project-123",
			wantRequests: []string{"google=", "google=project-123", "anthropic=project-123", "mistralai=project-123"},
		},
		{
			name:         "no project to retry with",
			needsQuota:   true,
			wantErr:      true,
			wantRequests: []string{"google="},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			var hits atomic.Int32
			garden := vertexModelGarden(&hits, "gemini-2.5-flash")
			provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				quotaProject := r.Header.Get("X-Goog-User-Project")
				mu.Lock()
				requests = append(requests, strings.Split(r.URL.Path, "/")[3]+"="+quotaProject)
				mu.Unlock()
				if tc.needsQuota && quotaProject == "" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `{"error":{"code":403,"message":"The aiplatform.googleapis.com API requires a quota project, which is not set by default.","status":"PERMISSION_DENIED"}}`)
					return
				}
				garden.ServeHTTP(w, r)
			}))
			key.VertexKeyConfig.ProjectID = *schemas.NewSecretVar(tc.projectID)
			key.Models = schemas.WhiteList{"*"}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp, bifrostErr := provider.listModelsByKey(ctx, key, &schemas.BifrostListModelsRequest{Provider: schemas.Vertex})
			switch {
			case tc.wantErr:
				if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
					t.Fatalf("want a 403 error, got %+v", bifrostErr)
				}
			case bifrostErr != nil:
				t.Fatalf("listModelsByKey: %s", bifrostErr.GetErrorString())
			case len(resp.Data) != 1:
				t.Errorf("listed %d models, want 1", len(resp.Data))
			}
			mu.Lock()
			if !reflect.DeepEqual(requests, tc.wantRequests) {
				t.Errorf("requests %q, want %q", requests, tc.wantRequests)
			}
			mu.Unlock()
		})
	}
}

// erroringTokenSource is a token source whose every Token call fails with err.
type erroringTokenSource struct{ err error }

func (s erroringTokenSource) Token() (*oauth2.Token, error) { return nil, s.err }

// A token failure on list models reports the underlying cause in the message (the only field the
// list-models warning and the UI tooltip show). Only an API-key-only key, which reaches the token
// path on an unfiltered listing, says "not supported": ListAllModels treats that as expected, while
// a WIF or service-account failure must surface as a real error.
func TestVertexListModelsTokenErrorSurfacesCause(t *testing.T) {
	for _, tc := range []struct {
		name          string
		apiKeyOnly    bool
		wantSupported bool
	}{
		{name: "oauth key", apiKeyOnly: false, wantSupported: true},
		{name: "api key only key", apiKeyOnly: true, wantSupported: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			provider, key := vertexOpenAIEndpointTestProvider(t, vertexModelGarden(&hits, "gemini-2.5-flash"))
			key.Models = schemas.WhiteList{"*"}
			if tc.apiKeyOnly {
				key.Value = *schemas.NewSecretVar("vertex-api-key")
				key.VertexKeyConfig.AuthCredentials = *schemas.NewSecretVar("")
			}
			cause := "vertex aws federation: aws region could not be determined"
			provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), erroringTokenSource{err: errors.New(cause)})

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, bifrostErr := provider.listModelsByKey(ctx, key, &schemas.BifrostListModelsRequest{Provider: schemas.Vertex, Unfiltered: true})
			if bifrostErr == nil || bifrostErr.Error == nil {
				t.Fatal("expected a token error")
			}
			msg := bifrostErr.Error.Message
			if !strings.Contains(msg, cause) {
				t.Errorf("message %q does not carry the cause %q", msg, cause)
			}
			if got := !strings.Contains(msg, "not supported"); got != tc.wantSupported {
				t.Errorf("message %q: classified supported = %v, want %v", msg, got, tc.wantSupported)
			}
			if n := hits.Load(); n != 0 {
				t.Errorf("Model Garden called %d times without a token", n)
			}
		})
	}
}

// Model Garden refuses API keys, so an API-key-only key keeps listing its configuration: the
// deployments its allowlist covers and its exact entries, without calling Model Garden.
func TestVertexListModelsAPIKeyOnlyKeyListsConfiguration(t *testing.T) {
	var hits atomic.Int32
	provider, key := vertexOpenAIEndpointTestProvider(t, vertexModelGarden(&hits, "gemini-2.5-flash"))
	key.VertexKeyConfig.AuthCredentials = *schemas.NewSecretVar("")
	key.Models = schemas.WhiteList{"regex:^gemini-.*$", "gemini-exact"}
	key.Aliases = schemas.KeyAliases{"gemini-tuned": {ModelID: "1234567890"}, "tuned": {ModelID: "9876543210"}}
	want := map[string]string{"vertex/gemini-tuned": "1234567890", "vertex/gemini-exact": ""}
	if got := listedVertexModels(t, provider, key); !reflect.DeepEqual(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("an API-key-only key called Model Garden %d times", n)
	}
}

// A key that lists buckets in batch_gcs_config serves file and batch operations for
// those buckets only, and within a bucket's prefix when one is set. A key that
// lists none keeps accepting whichever bucket the request names.
func TestKeysAllowingGCSObject(t *testing.T) {
	open := schemas.Key{ID: "open", VertexKeyConfig: &schemas.VertexKeyConfig{}}
	emptyList := schemas.Key{ID: "empty-list", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{}}}
	noConfig := schemas.Key{ID: "no-config"}
	listed := schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{
		{BucketName: "team-batch", Prefix: "jobs/"},
		{BucketName: "team-files"},
		{BucketName: "team-bare", Prefix: "/jobs"},
	}}}}

	tests := []struct {
		name      string
		keys      []schemas.Key
		bucket    string
		objectKey string
		wantIDs   []string
	}{
		{name: "a key with no list accepts any bucket", keys: []schemas.Key{open, emptyList, noConfig}, bucket: "anything", objectKey: "a/b", wantIDs: []string{"open", "empty-list", "no-config"}},
		{name: "a listed bucket is accepted", keys: []schemas.Key{listed}, bucket: "team-files", objectKey: "a/b.jsonl", wantIDs: []string{"listed"}},
		{name: "a listed bucket without a prefix accepts its root", keys: []schemas.Key{listed}, bucket: "team-files", objectKey: "", wantIDs: []string{"listed"}},
		{name: "an unlisted bucket is refused", keys: []schemas.Key{listed}, bucket: "someone-elses", objectKey: "a/b.jsonl"},
		{name: "the bucket name must match exactly", keys: []schemas.Key{listed}, bucket: "team-files-private", objectKey: "a"},
		{name: "inside the configured prefix is accepted", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "jobs/input.jsonl", wantIDs: []string{"listed"}},
		{name: "the prefix itself is accepted", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "jobs/", wantIDs: []string{"listed"}},
		{name: "a prefix without a trailing slash is a folder", keys: []schemas.Key{listed}, bucket: "team-bare", objectKey: "jobs/input.jsonl", wantIDs: []string{"listed"}},
		{name: "a sibling of a prefix without a trailing slash is refused", keys: []schemas.Key{listed}, bucket: "team-bare", objectKey: "jobs-archive/x"},
		{name: "outside the configured prefix is refused", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "private/key.pem"},
		{name: "a sibling of the prefix is refused", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "jobs-archive/x"},
		{name: "a parent segment in the object key is refused", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "jobs/../private/key.pem"},
		{name: "the bucket root is refused when a prefix is set", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: ""},
		{name: "only the keys that list the bucket are used", keys: []schemas.Key{listed, open}, bucket: "someone-elses", objectKey: "a", wantIDs: []string{"open"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, bifrostErr := keysAllowingGCSObject(tt.keys, tt.bucket, tt.objectKey)
			if len(tt.wantIDs) == 0 {
				if bifrostErr == nil {
					t.Fatalf("expected a refusal, got keys %v", got)
				}
				if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
					t.Fatalf("expected status 403, got %v", bifrostErr.StatusCode)
				}
				return
			}
			if bifrostErr != nil {
				t.Fatalf("unexpected refusal: %v", bifrostErr.Error.Message)
			}
			ids := make([]string, 0, len(got))
			for _, k := range got {
				ids = append(ids, k.ID)
			}
			if strings.Join(ids, ",") != strings.Join(tt.wantIDs, ",") {
				t.Fatalf("keys = %v, want %v", ids, tt.wantIDs)
			}
		})
	}
}

// File and batch operations refuse a location outside the key's bucket list before a
// token is attached or a request is sent.
func TestVertexFileOperationsFollowTheKeyBucketList(t *testing.T) {
	var upstreamCalls atomic.Int32
	provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	key.ID = "listed"
	key.VertexKeyConfig.BatchGCSConfig = &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files", Prefix: "uploads/"}}}
	keys := []schemas.Key{key}
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	model := "gemini-2.5-flash"

	requireForbidden := func(t *testing.T, bifrostErr *schemas.BifrostError) {
		t.Helper()
		if bifrostErr == nil {
			t.Fatal("expected a refusal, got none")
		}
		if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected status 403, got %v (error: %+v)", bifrostErr.StatusCode, bifrostErr.Error)
		}
		if calls := upstreamCalls.Load(); calls != 0 {
			t.Fatalf("expected no upstream request, got %d", calls)
		}
	}

	t.Run("retrieve", func(t *testing.T) {
		_, bifrostErr := provider.FileRetrieve(ctx, keys, &schemas.BifrostFileRetrieveRequest{Provider: schemas.Vertex, FileID: "gs://other-bucket/uploads/a.jsonl"})
		requireForbidden(t, bifrostErr)
	})
	t.Run("content outside the prefix", func(t *testing.T) {
		_, bifrostErr := provider.FileContent(ctx, keys, &schemas.BifrostFileContentRequest{Provider: schemas.Vertex, FileID: "gs://team-files/private/a.jsonl"})
		requireForbidden(t, bifrostErr)
	})
	t.Run("delete", func(t *testing.T) {
		_, bifrostErr := provider.FileDelete(ctx, keys, &schemas.BifrostFileDeleteRequest{Provider: schemas.Vertex, FileID: "gs://other-bucket/uploads/a.jsonl"})
		requireForbidden(t, bifrostErr)
	})
	t.Run("list", func(t *testing.T) {
		_, bifrostErr := provider.FileList(ctx, keys, &schemas.BifrostFileListRequest{
			Provider:      schemas.Vertex,
			StorageConfig: &schemas.FileStorageConfig{GCS: &schemas.GCSStorageConfig{Bucket: "other-bucket"}},
		})
		requireForbidden(t, bifrostErr)
	})
	t.Run("list outside the prefix", func(t *testing.T) {
		_, bifrostErr := provider.FileList(ctx, keys, &schemas.BifrostFileListRequest{
			Provider:      schemas.Vertex,
			StorageConfig: &schemas.FileStorageConfig{GCS: &schemas.GCSStorageConfig{Bucket: "team-files"}},
		})
		requireForbidden(t, bifrostErr)
	})
	t.Run("upload", func(t *testing.T) {
		_, bifrostErr := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{
			Provider: schemas.Vertex, Filename: "a.jsonl", File: []byte("{}"),
			StorageConfig: &schemas.FileStorageConfig{GCS: &schemas.GCSStorageConfig{Bucket: "other-bucket", Prefix: "uploads/"}},
		})
		requireForbidden(t, bifrostErr)
	})
	t.Run("resumable upload outside the prefix", func(t *testing.T) {
		_, bifrostErr := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{
			Provider: schemas.Vertex, Filename: "a.jsonl",
			StorageConfig: &schemas.FileStorageConfig{GCS: &schemas.GCSStorageConfig{Bucket: "team-files", Prefix: "private/"}},
		})
		requireForbidden(t, bifrostErr)
	})
	t.Run("batch output location", func(t *testing.T) {
		_, bifrostErr := provider.BatchCreate(ctx, key, &schemas.BifrostBatchCreateRequest{
			Provider: schemas.Vertex, Model: &model, InputFileID: "gs://team-files/uploads/in.jsonl",
			OutputFolder: &schemas.BatchOutputFolder{URL: "gs://other-bucket/out/"},
		})
		requireForbidden(t, bifrostErr)
	})
	t.Run("batch input location", func(t *testing.T) {
		_, bifrostErr := provider.BatchCreate(ctx, key, &schemas.BifrostBatchCreateRequest{
			Provider: schemas.Vertex, Model: &model, InputFileID: "gs://team-files/private/in.jsonl",
			OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
		})
		requireForbidden(t, bifrostErr)
	})
	t.Run("gs url read for a claude model", func(t *testing.T) {
		fileURL := "gs://other-bucket/uploads/report.pdf"
		_, bifrostErr := provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{
			Provider: schemas.Vertex, Model: "claude-sonnet-4-5",
			Input: []schemas.ChatMessage{{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
					{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{FileURL: &fileURL}},
				}},
			}},
		})
		requireForbidden(t, bifrostErr)
	})
}

// The bucket list is applied to the job body that is sent, so the locations are read in
// every spelling Vertex accepts and every time a field appears.
func TestVertexBatchJobGCSLocations(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		want        []string
		wantOutputs []string
	}{
		{
			name: "typed body",
			body: `{"displayName":"job","inputConfig":{"instancesFormat":"jsonl","gcsSource":{"uris":["gs://in/a.jsonl","gs://in/b.jsonl"]}},"outputConfig":{"predictionsFormat":"jsonl","gcsDestination":{"outputUriPrefix":"gs://out/dir/"}}}`,
			want: []string{"gs://in/a.jsonl", "gs://in/b.jsonl"}, wantOutputs: []string{"gs://out/dir/"},
		},
		{
			name: "snake case fields",
			body: `{"input_config":{"gcs_source":{"uris":["gs://in/a.jsonl"]}},"output_config":{"gcs_destination":{"output_uri_prefix":"gs://out/dir/"}}}`,
			want: []string{"gs://in/a.jsonl"}, wantOutputs: []string{"gs://out/dir/"},
		},
		{
			name:        "a repeated field is read every time",
			body:        `{"outputConfig":{"gcsDestination":{"outputUriPrefix":"gs://one/"}},"outputConfig":{"gcsDestination":{"outputUriPrefix":"gs://two/"}}}`,
			wantOutputs: []string{"gs://one/", "gs://two/"},
		},
		{
			name: "a job without cloud storage locations",
			body: `{"inputConfig":{"bigquerySource":{"inputUri":"bq://p.d.t"}},"outputConfig":{"bigqueryDestination":{"outputUri":"bq://p.d"}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputs, outputs := vertexBatchJobGCSLocations([]byte(tt.body))
			if !reflect.DeepEqual(inputs, tt.want) || !reflect.DeepEqual(outputs, tt.wantOutputs) {
				t.Fatalf("inputs = %v, outputs = %v; want %v and %v", inputs, outputs, tt.want, tt.wantOutputs)
			}
		})
	}
}

// A location inside the key's bucket list is served as before.
func TestVertexFileOperationsServeListedBuckets(t *testing.T) {
	var gotPath atomic.Value
	provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"uploads/a.jsonl","size":"2"}`))
	}))
	key.VertexKeyConfig.BatchGCSConfig = &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files", Prefix: "uploads"}}}
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

	resp, bifrostErr := provider.FileRetrieve(ctx, []schemas.Key{key}, &schemas.BifrostFileRetrieveRequest{Provider: schemas.Vertex, FileID: "gs://team-files/uploads/a.jsonl"})
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %+v", bifrostErr.Error)
	}
	if resp.Bytes != 2 {
		t.Fatalf("bytes = %d, want 2", resp.Bytes)
	}
	if path, _ := gotPath.Load().(string); !strings.HasSuffix(path, "/b/team-files/o/uploads%2Fa.jsonl") {
		t.Fatalf("upstream path = %q", path)
	}
}

// Batch locations follow the key's bucket list the way file operations do: the results a
// finished job wrote, the output folder in either spelling, and the input Bifrost generates
// for an inline batch.
// TestKeysAllowingGCSObjectCostsNothingWithoutBucketLists pins that the bucket-list filter is
// free when it is off. Every file list, retrieve, delete and content call passes through it, and
// a key with no batch_gcs_config bucket list allows every object, so the keys are returned as they
// are, with no copy.
func TestKeysAllowingGCSObjectCostsNothingWithoutBucketLists(t *testing.T) {
	keys := []schemas.Key{{ID: "a", VertexKeyConfig: &schemas.VertexKeyConfig{}}, {ID: "b"}}
	got, err := keysAllowingGCSObject(keys, "team-files", "uploads/doc.pdf")
	if err != nil || len(got) != len(keys) || &got[0] != &keys[0] {
		t.Fatalf("got %v, %v; want the keys passed in, not a copy", got, err)
	}
	if allocs := testing.AllocsPerRun(100, func() { _, _ = keysAllowingGCSObject(keys, "team-files", "uploads/doc.pdf") }); allocs != 0 {
		t.Fatalf("allocs = %v, want 0 with no bucket list", allocs)
	}
	if _, err := keysAllowingGCSObject(nil, "team-files", "uploads/doc.pdf"); err == nil {
		t.Fatal("no keys at all must still be refused")
	}
}

// BenchmarkKeysAllowingGCSObject measures the bucket-list filter every Vertex file operation runs,
// with the feature off (no key lists buckets) and on.
func BenchmarkKeysAllowingGCSObject(b *testing.B) {
	unlisted := []schemas.Key{{ID: "a", VertexKeyConfig: &schemas.VertexKeyConfig{}}, {ID: "b", VertexKeyConfig: &schemas.VertexKeyConfig{}}}
	listedKey := schemas.Key{ID: "c", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files", Prefix: "uploads/"}}}}}
	for name, keys := range map[string][]schemas.Key{"no_bucket_list": unlisted, "bucket_list": append(append([]schemas.Key{}, unlisted...), listedKey)} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = keysAllowingGCSObject(keys, "team-files", "uploads/doc.pdf")
			}
		})
	}
}

// BenchmarkClassifyURLSource covers the common https document (now one host lookup first) and a
// YouTube URL on a Gemini-family model.
func BenchmarkClassifyURLSource(b *testing.B) {
	for _, c := range []struct{ name, url string }{
		{"https_document", "https://example.com/letters/2024ltr.pdf"},
		{"youtube", "https://www.youtube.com/watch?v=jNQXAC9IVRw"},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = classifyURLSource(c.url, false)
			}
		})
	}
}

func TestVertexBatchLocationsFollowTheKeyBucketList(t *testing.T) {
	listed := func() schemas.Key {
		return schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{
			{BucketName: "team-files", Prefix: "uploads/"},
			{BucketName: "team-open"},
		}}}}
	}
	open := schemas.Key{ID: "open", VertexKeyConfig: &schemas.VertexKeyConfig{}}

	t.Run("results are read only from an output the key lists", func(t *testing.T) {
		var storageCalls atomic.Int32
		jobOutput := atomic.Value{}
		jobOutput.Store("gs://other-bucket/out/prediction-1")
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "batchPredictionJobs") {
				_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"` + jobOutput.Load().(string) + `"}}`))
				return
			}
			storageCalls.Add(1)
			_, _ = w.Write([]byte(`{"items":[]}`))
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

		_, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"})
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected a 403 for a job whose output is outside the bucket list, got %+v", bifrostErr)
		}
		if calls := storageCalls.Load(); calls != 0 {
			t.Fatalf("the output outside the bucket list was read with the key's credentials (%d storage requests)", calls)
		}

		jobOutput.Store("gs://team-files/uploads/out/prediction-1")
		if _, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"}); bifrostErr != nil {
			t.Fatalf("results inside the bucket list are still read: %+v", bifrostErr.Error)
		}
		if calls := storageCalls.Load(); calls == 0 {
			t.Fatal("expected the listed output to be read")
		}
	})

	// The listing is asked for under the directory the job reports, separators and all: uploads//
	// is not uploads/, which also holds every other job's output. Whatever the listing returns,
	// every object is checked before it is read.
	t.Run("a listed object outside the key's prefix is not read", func(t *testing.T) {
		var downloads atomic.Int32
		var listedPrefix atomic.Value
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(r.URL.Path, "batchPredictionJobs"):
				_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"gs://team-files/uploads//"}}`))
			case r.URL.Query().Get("alt") == "media":
				downloads.Add(1)
				_, _ = w.Write([]byte(`{"response":{"candidates":[]}}`))
			default:
				listedPrefix.Store(r.URL.Query().Get("prefix"))
				_, _ = w.Write([]byte(`{"items":[{"name":"uploads/other/predictions-0.jsonl"}]}`))
			}
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files", Prefix: "uploads//"}}}
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

		resp, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %+v", bifrostErr.Error)
		}
		if got, _ := listedPrefix.Load().(string); got != "uploads//" {
			t.Fatalf("the listing was asked for under %q, want the job's own directory %q", got, "uploads//")
		}
		if got := downloads.Load(); got != 0 {
			t.Fatalf("an object outside the key's prefix was downloaded (%d reads)", got)
		}
		if len(resp.Results) != 0 {
			t.Fatalf("results from outside the key's prefix were returned: %+v", resp.Results)
		}
	})

	// Every key is tried, so a key that may read the output still can. When none can, the caller
	// is told the output is outside the bucket list, not that the job does not exist.
	t.Run("the bucket refusal is kept when a later key cannot find the job", func(t *testing.T) {
		var otherLookups atomic.Int32
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "project-other") {
				otherLookups.Add(1)
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"message":"job not found","status":"NOT_FOUND"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"gs://other-bucket/out/prediction-1"}}`))
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
		other := schemas.Key{ID: "other-project", Value: key.Value, VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar("project-other"), Region: key.VertexKeyConfig.Region, AuthCredentials: *schemas.NewSecretVar("other-credentials"),
		}}
		provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(other)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

		_, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key, other}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"})
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected the bucket list 403, got %+v", bifrostErr)
		}
		// The 403 alone would also come from stopping at the first key's refusal.
		if got := otherLookups.Load(); got != 1 {
			t.Fatalf("the second key looked the job up %d times, want 1: every key is tried before the refusal is returned", got)
		}
	})

	// A later key that found the job and may read its output, but could not read it, says more
	// than an earlier key's refusal: the caller is told the read failed, not that the output is
	// outside the bucket list.
	t.Run("a later key's read failure is returned ahead of the bucket refusal", func(t *testing.T) {
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(r.URL.Path, "project-other"):
				_, _ = w.Write([]byte(`{"name":"projects/project-other/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"gs://team-files/uploads/out/prediction-1"}}`))
			case strings.Contains(r.URL.Path, "batchPredictionJobs"):
				_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"gs://other-bucket/out/prediction-1"}}`))
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":503,"message":"backend unavailable"}}`))
			}
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
		other := schemas.Key{ID: "other-project", Value: key.Value, VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar("project-other"), Region: key.VertexKeyConfig.Region, AuthCredentials: *schemas.NewSecretVar("other-credentials"),
			BatchGCSConfig: listed().VertexKeyConfig.BatchGCSConfig,
		}}
		provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(other)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

		_, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key, other}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"})
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected the storage 503 from the key that may read the output, got %+v", bifrostErr)
		}
	})

	t.Run("an output folder is accepted with or without its trailing slash", func(t *testing.T) {
		for _, uri := range []string{"gs://team-files/uploads", "gs://team-files/uploads/", "gs://team-files/uploads/out"} {
			if _, bifrostErr := keysAllowingGCSFolderURI([]schemas.Key{listed()}, uri); bifrostErr != nil {
				t.Errorf("folder %q is inside the listed prefix: %s", uri, bifrostErr.Error.Message)
			}
		}
		for _, uri := range []string{"gs://team-files/uploads-archive", "gs://team-files/private/", "gs://team-files/"} {
			if _, bifrostErr := keysAllowingGCSFolderURI([]schemas.Key{listed()}, uri); bifrostErr == nil {
				t.Errorf("folder %q is outside the listed prefix", uri)
			}
		}
	})

	t.Run("generated inline input stays inside the prefix that covers the output", func(t *testing.T) {
		key := listed()
		for _, outKey := range []string{"uploads/", "uploads", "uploads/out/"} {
			inputPrefix := vertexBatchInputPrefix(key, "team-files", outKey)
			objectKey := gcsObjectKey(inputPrefix, "job-input.jsonl")
			if !keyAllowsGCSObject(key, "team-files", objectKey) {
				t.Errorf("output %q put the input at %q, which the key may not write", outKey, objectKey)
			}
		}
		// A prefix with repeated separators is taken as written: "uploads//" is not "uploads/".
		doubled := schemas.Key{ID: "doubled", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{
			{BucketName: "team-files", Prefix: "uploads//"},
		}}}}
		for _, outKey := range []string{"uploads//", "uploads//out/"} {
			inputPrefix := vertexBatchInputPrefix(doubled, "team-files", outKey)
			objectKey := gcsObjectKey(inputPrefix, "job-input.jsonl")
			if !keyAllowsGCSObject(doubled, "team-files", objectKey) {
				t.Errorf("output %q under prefix uploads// put the input at %q, which the key may not write", outKey, objectKey)
			}
		}
		// A sibling of the output is kept wherever the key may write it.
		if got := vertexBatchInputPrefix(key, "team-files", "uploads/out/"); got != "uploads/input" {
			t.Errorf("input prefix = %q, want the output's sibling uploads/input", got)
		}
		if got := vertexBatchInputPrefix(open, "anything", "out/"); got != "input" {
			t.Errorf("input prefix for a key with no list = %q, want input", got)
		}
		if got := vertexBatchInputPrefix(key, "team-open", "out/"); got != "input" {
			t.Errorf("input prefix in a listed bucket with no prefix = %q, want input", got)
		}
	})

	// The job body and the generated input are checked before the input is uploaded, so a
	// refused inline batch writes nothing to Cloud Storage.
	t.Run("an inline batch is refused before its input is uploaded", func(t *testing.T) {
		model := "gemini-2.5-flash"
		inlineItem := func(fileURI string) schemas.BatchRequestItem {
			parts := []any{map[string]any{"text": "hi"}}
			if fileURI != "" {
				parts = append(parts, map[string]any{"fileData": map[string]any{"mimeType": "application/pdf", "fileUri": fileURI}})
			}
			return schemas.BatchRequestItem{CustomID: "one", Body: map[string]any{"contents": []any{map[string]any{"role": "user", "parts": parts}}}}
		}
		cases := map[string]*schemas.BifrostBatchCreateRequest{
			"extra_params move the output outside the list": {
				Provider: schemas.Vertex, Model: &model, Requests: []schemas.BatchRequestItem{inlineItem("")},
				OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
				ExtraParams:  map[string]any{"outputConfig": map[string]any{"gcsDestination": map[string]any{"outputUriPrefix": "gs://other-bucket/x/"}}},
			},
			"an inline request names a file outside the list": {
				Provider: schemas.Vertex, Model: &model,
				Requests:     []schemas.BatchRequestItem{{CustomID: "zero", Body: map[string]any{"contents": []any{}}}, inlineItem("gs://other-bucket/doc.pdf")},
				OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
			},
		}
		for name, request := range cases {
			t.Run(name, func(t *testing.T) {
				var uploads, jobCreates atomic.Int32
				provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasPrefix(r.URL.Path, "/upload/storage/v1"):
						uploads.Add(1)
					case strings.Contains(r.URL.Path, "batchPredictionJobs"):
						jobCreates.Add(1)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"name":"uploads/bifrost-batch-input/job-input.jsonl","bucket":"team-files"}`))
				}))
				key.ID = "listed"
				key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

				_, bifrostErr := provider.BatchCreate(ctx, key, request)
				if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
					t.Fatalf("expected the bucket list 403, got %+v", bifrostErr)
				}
				if got := uploads.Load(); got != 0 {
					t.Fatalf("the generated input was uploaded %d times before the refusal, want 0", got)
				}
				if got := jobCreates.Load(); got != 0 {
					t.Fatalf("the job was created %d times, want 0", got)
				}
			})
		}

		t.Run("an inline batch inside the list is uploaded and created", func(t *testing.T) {
			var uploads, jobCreates atomic.Int32
			// The job must name the object that was uploaded, not only follow an upload.
			var uploadedURI string
			var jobInputs []string
			provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch {
				case strings.HasPrefix(r.URL.Path, "/upload/storage/v1"):
					uploads.Add(1)
					bucket := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/upload/storage/v1/b/"), "/o")
					// The object name is in the multipart metadata part.
					if _, rest, ok := strings.Cut(string(body), `"name":"`); ok {
						name, _, _ := strings.Cut(rest, `"`)
						uploadedURI = "gs://" + bucket + "/" + name
					}
				case strings.Contains(r.URL.Path, "batchPredictionJobs"):
					jobCreates.Add(1)
					var job struct {
						InputConfig struct {
							GCSSource struct {
								URIs []string `json:"uris"`
							} `json:"gcsSource"`
						} `json:"inputConfig"`
					}
					_ = json.Unmarshal(body, &job)
					jobInputs = job.InputConfig.GCSSource.URIs
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_PENDING"}`))
			}))
			key.ID = "listed"
			key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
			ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			_, bifrostErr := provider.BatchCreate(ctx, key, &schemas.BifrostBatchCreateRequest{
				Provider: schemas.Vertex, Model: &model, Requests: []schemas.BatchRequestItem{inlineItem("gs://team-files/uploads/doc.pdf")},
				OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
			})
			if bifrostErr != nil {
				t.Fatalf("unexpected error: %+v", bifrostErr.Error)
			}
			if uploads.Load() != 1 || jobCreates.Load() != 1 {
				t.Fatalf("uploads = %d, job creates = %d; want 1 and 1", uploads.Load(), jobCreates.Load())
			}
			if uploadedURI == "" || len(jobInputs) != 1 || jobInputs[0] != uploadedURI {
				t.Fatalf("the job reads %v, want the uploaded object %q", jobInputs, uploadedURI)
			}
		})

		// extra_params can point an inline batch at another manifest. The job then reads that
		// manifest, so it is checked before anything is written, and the generated input,
		// which the job would never read, is not uploaded.
		for name, tc := range map[string]struct {
			manifestFile string
			wantStatus   int // 0: created
		}{
			"a replacement manifest inside the list is checked and nothing is uploaded":              {manifestFile: "gs://team-files/uploads/doc.pdf"},
			"a replacement manifest that names a file outside the list is refused before any upload": {manifestFile: "gs://other-bucket/doc.pdf", wantStatus: http.StatusForbidden},
		} {
			t.Run(name, func(t *testing.T) {
				var uploads, jobCreates, reads atomic.Int32
				manifest := `{"request":{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"application/pdf","fileUri":"` + tc.manifestFile + `"}}]}]}}` + "\n"
				provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case strings.HasPrefix(r.URL.Path, "/upload/storage/v1"):
						uploads.Add(1)
						_, _ = w.Write([]byte(`{"name":"uploads/out-input.jsonl","bucket":"team-files"}`))
					case strings.Contains(r.URL.Path, "batchPredictionJobs"):
						jobCreates.Add(1)
						_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_PENDING"}`))
					case r.URL.Query().Get("alt") == "media":
						reads.Add(1)
						_, _ = w.Write([]byte(manifest))
					default:
						_, _ = w.Write([]byte(`{"name":"uploads/replacement.jsonl","bucket":"team-files","generation":"7","size":"` + strconv.Itoa(len(manifest)) + `"}`))
					}
				}))
				key.ID = "listed"
				key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

				_, bifrostErr := provider.BatchCreate(ctx, key, &schemas.BifrostBatchCreateRequest{
					Provider: schemas.Vertex, Model: &model, Requests: []schemas.BatchRequestItem{inlineItem("gs://team-files/uploads/doc.pdf")},
					OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
					ExtraParams:  map[string]any{"inputConfig": map[string]any{"gcsSource": map[string]any{"uris": []any{"gs://team-files/uploads/replacement.jsonl"}}}},
				})
				if tc.wantStatus == 0 {
					if bifrostErr != nil {
						t.Fatalf("unexpected error: %+v", bifrostErr.Error)
					}
					if jobCreates.Load() != 1 {
						t.Fatalf("job creates = %d, want 1", jobCreates.Load())
					}
				} else if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != tc.wantStatus {
					t.Fatalf("expected status %d, got %+v", tc.wantStatus, bifrostErr)
				}
				if got := uploads.Load(); got != 0 {
					t.Fatalf("the unused generated input was uploaded %d times, want 0", got)
				}
				if got := reads.Load(); got != 1 {
					t.Fatalf("the replacement manifest was read %d times, want once", got)
				}
			})
		}
	})

	// A file batch is checked on the job body that is sent, extra_params included, and the
	// manifest it reads is checked line by line, since Vertex reads every file a line names with
	// the key's credentials.
	t.Run("file batches follow the job body and the manifest that are sent", func(t *testing.T) {
		model := "gemini-2.5-flash"
		manifest := func(fileURI string) string {
			return `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"},{"fileData":{"mimeType":"application/pdf","fileUri":"` + fileURI + `"}}]}]}}` + "\n"
		}
		tests := []struct {
			name       string
			request    *schemas.BifrostBatchCreateRequest
			manifest   string
			size       string
			wantStatus int // 0: created
			wantPaths  map[string]string
			wantReads  int32
			// readFrom is the manifest the job reads, the only object the test serves; empty
			// means the request's InputFileID.
			readFrom string
		}{
			{
				name: "extra_params that move a file batch's output into the list are honored",
				request: &schemas.BifrostBatchCreateRequest{
					Provider: schemas.Vertex, Model: &model, InputFileID: "gs://team-files/uploads/in.jsonl",
					OutputFolder: &schemas.BatchOutputFolder{URL: "gs://other-bucket/out/"},
					ExtraParams:  map[string]any{"outputConfig": map[string]any{"gcsDestination": map[string]any{"outputUriPrefix": "gs://team-files/uploads/out/"}}},
				},
				manifest:  manifest("gs://team-files/uploads/doc.pdf"),
				wantPaths: map[string]string{"outputConfig.gcsDestination.outputUriPrefix": "gs://team-files/uploads/out/"},
				wantReads: 1,
			},
			{
				name: "extra_params that move a file batch's input into the list are honored",
				request: &schemas.BifrostBatchCreateRequest{
					Provider: schemas.Vertex, Model: &model, InputFileID: "gs://other-bucket/in.jsonl",
					OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
					ExtraParams:  map[string]any{"inputConfig": map[string]any{"gcsSource": map[string]any{"uris": []any{"gs://team-files/uploads/in.jsonl"}}}},
				},
				manifest:  manifest("gs://team-files/uploads/doc.pdf"),
				wantPaths: map[string]string{"inputConfig.gcsSource.uris.0": "gs://team-files/uploads/in.jsonl"},
				wantReads: 1,
				readFrom:  "gs://team-files/uploads/in.jsonl",
			},
			{
				name: "a manifest inside the list is read and the job is created",
				request: &schemas.BifrostBatchCreateRequest{
					Provider: schemas.Vertex, Model: &model, InputFileID: "gs://team-files/uploads/in.jsonl",
					OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
				},
				manifest:  manifest("gs://team-files/uploads/doc.pdf"),
				wantReads: 1,
			},
			{
				name: "a manifest line that names a file outside the list is refused",
				request: &schemas.BifrostBatchCreateRequest{
					Provider: schemas.Vertex, Model: &model, InputFileID: "gs://team-files/uploads/in.jsonl",
					OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
				},
				manifest:   manifest("gs://team-files/uploads/doc.pdf") + manifest("gs://other-bucket/doc.pdf"),
				wantStatus: http.StatusForbidden,
				wantReads:  1,
			},
			{
				name: "a manifest over the size limit is refused without being read",
				request: &schemas.BifrostBatchCreateRequest{
					Provider: schemas.Vertex, Model: &model, InputFileID: "gs://team-files/uploads/in.jsonl",
					OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
				},
				manifest:   manifest("gs://team-files/uploads/doc.pdf"),
				size:       "209715200",
				wantStatus: http.StatusBadRequest,
			},
			{
				name: "a wildcard input cannot be read line by line and is refused",
				request: &schemas.BifrostBatchCreateRequest{
					Provider: schemas.Vertex, Model: &model, InputFileID: "gs://team-files/uploads/*.jsonl",
					OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"},
				},
				wantStatus: http.StatusBadRequest,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var reads, jobCreates, strayReads atomic.Int32
				var jobBody, readRange atomic.Value
				readFrom := tt.readFrom
				if readFrom == "" {
					readFrom = tt.request.InputFileID
				}
				manifestPath := "/b/" + strings.Replace(strings.TrimPrefix(readFrom, "gs://"), "/", "/o/", 1)
				provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case strings.HasPrefix(r.URL.Path, "/storage/v1/") && !strings.HasSuffix(r.URL.Path, manifestPath):
						// Any object but the manifest the job reads: checking it proves nothing.
						strayReads.Add(1)
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`))
					case strings.Contains(r.URL.Path, "batchPredictionJobs"):
						jobCreates.Add(1)
						body, _ := io.ReadAll(r.Body)
						jobBody.Store(string(body))
						_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_PENDING"}`))
					case r.URL.Query().Get("alt") == "media":
						reads.Add(1)
						readRange.Store(r.Header.Get("Range"))
						if r.URL.Query().Get("generation") != "7" {
							// The object was replaced after its size was checked: a read by name
							// gets the replacement, which names a file outside the list.
							_, _ = w.Write([]byte(manifest("gs://other-bucket/swapped.pdf")))
							return
						}
						_, _ = w.Write([]byte(tt.manifest))
					default:
						size := tt.size
						if size == "" {
							size = strconv.Itoa(len(tt.manifest))
						}
						_, _ = w.Write([]byte(`{"name":"uploads/in.jsonl","bucket":"team-files","generation":"7","size":"` + size + `"}`))
					}
				}))
				key.ID = "listed"
				key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

				_, bifrostErr := provider.BatchCreate(ctx, key, tt.request)
				if tt.wantStatus == 0 {
					if bifrostErr != nil {
						t.Fatalf("unexpected error: %+v", bifrostErr.Error)
					}
					if got := jobCreates.Load(); got != 1 {
						t.Fatalf("job creates = %d, want 1", got)
					}
				} else {
					if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != tt.wantStatus {
						t.Fatalf("expected status %d, got %+v", tt.wantStatus, bifrostErr)
					}
					if got := jobCreates.Load(); got != 0 {
						t.Fatalf("the job was created %d times, want 0", got)
					}
				}
				if got := reads.Load(); got != tt.wantReads {
					t.Fatalf("manifest reads = %d, want %d", got, tt.wantReads)
				}
				if got, _ := readRange.Load().(string); tt.wantReads > 0 && got != "bytes=0-"+strconv.Itoa(vertexBatchManifestMaxBytes) {
					t.Fatalf("manifest read Range = %q, want it bounded to the manifest limit", got)
				}
				if got := strayReads.Load(); got != 0 {
					t.Fatalf("%d storage requests named an object other than %s, the manifest the job reads", got, readFrom)
				}
				body, _ := jobBody.Load().(string)
				for path, want := range tt.wantPaths {
					if got := gjson.Get(body, path).String(); got != want {
						t.Errorf("sent job body %s = %q, want %q; body: %s", path, got, want, body)
					}
				}
			})
		}
	})

	t.Run("a key that lists no bucket does not have its job body scanned", func(t *testing.T) {
		body := []byte(`{"inputConfig":{"gcsSource":{"uris":["gs://in/a.jsonl"]}},"outputConfig":{"gcsDestination":{"outputUriPrefix":"gs://out/dir/"}}}`)
		if bifrostErr := vertexBatchJobLocationsRefusal(open, body); bifrostErr != nil {
			t.Fatalf("unexpected refusal: %s", bifrostErr.Error.Message)
		}
		if allocs := testing.AllocsPerRun(100, func() { _ = vertexBatchJobLocationsRefusal(open, body) }); allocs != 0 {
			t.Fatalf("an unrestricted key paid %.0f allocations for the body scan", allocs)
		}
		if bifrostErr := vertexBatchJobLocationsRefusal(listed(), body); bifrostErr == nil {
			t.Fatal("a restricted key's job body is still checked")
		}
		ok := []byte(`{"inputConfig":{"gcsSource":{"uris":["gs://team-files/uploads/a.jsonl"]}},"outputConfig":{"gcsDestination":{"outputUriPrefix":"gs://team-files/uploads"}}}`)
		if bifrostErr := vertexBatchJobLocationsRefusal(listed(), ok); bifrostErr != nil {
			t.Fatalf("a body naming listed locations is accepted: %s", bifrostErr.Error.Message)
		}
	})
}

// The job body check runs on every batch create. A key that lists no buckets pays a nil check.
func BenchmarkVertexBatchJobLocationsRefusal(b *testing.B) {
	body := []byte(`{"displayName":"job","inputConfig":{"instancesFormat":"jsonl","gcsSource":{"uris":["gs://team-files/uploads/a.jsonl"]}},"outputConfig":{"predictionsFormat":"jsonl","gcsDestination":{"outputUriPrefix":"gs://team-files/uploads/out/"}}}`)
	open := schemas.Key{ID: "open", VertexKeyConfig: &schemas.VertexKeyConfig{}}
	listed := schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files", Prefix: "uploads/"}}}}}
	b.Run("no bucket list", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = vertexBatchJobLocationsRefusal(open, body)
		}
	})
	b.Run("listed bucket and prefix", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = vertexBatchJobLocationsRefusal(listed, body)
		}
	})
}

// TestVertexPassthroughStreamBodyAsksForUsage pins which streamed Vertex passthrough bodies ask for
// a usage frame: the OpenAI-compatible MaaS chat and text completion routes and a Mistral chat on
// :streamRawPredict or :rawPredict get stream_options.include_usage, as the typed routes send it;
// Anthropic, Gemini and Responses paths, non-streamed bodies, non-chat Mistral bodies and non-POST
// requests go upstream as written.
func TestVertexPassthroughStreamBodyAsksForUsage(t *testing.T) {
	t.Parallel()

	const (
		base       = "/projects/p/locations/us-central1"
		chat       = `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`
		chatUsage  = `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":true}}`
		unstreamed = `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	)
	tests := []struct {
		name, method, path, body, want string
	}{
		{"MaaS chat completion asks for usage", "POST", base + "/endpoints/openapi/chat/completions", chat, chatUsage},
		{"MaaS text completion asks for usage", "POST", base + "/endpoints/openapi/completions", `{"prompt":"hi","stream":true}`, `{"prompt":"hi","stream":true,"stream_options":{"include_usage":true}}`},
		{"Mistral chat on streamRawPredict asks for usage", "POST", base + "/publishers/mistralai/models/mistral-large:streamRawPredict", chat, chatUsage},
		{"Mistral chat on rawPredict asks for usage", "POST", base + "/publishers/mistralai/models/mistral-large:rawPredict?alt=sse", chat, chatUsage},
		{"MaaS caller include_usage true is unchanged", "POST", base + "/endpoints/openapi/chat/completions", chatUsage, chatUsage},
		{"MaaS non-streamed chat is unchanged", "POST", base + "/endpoints/openapi/chat/completions", unstreamed, unstreamed},
		{"Mistral body without messages is unchanged", "POST", base + "/publishers/mistralai/models/codestral:streamRawPredict", `{"model":"codestral","prompt":"def","suffix":"","stream":true}`, `{"model":"codestral","prompt":"def","suffix":"","stream":true}`},
		{"Mistral messages named twice follows the last one", "POST", base + "/publishers/mistralai/models/mistral-large:streamRawPredict", `{"messages":"x","model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`, `{"messages":"x","model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":true}}`},
		{"Mistral messages only inside metadata is unchanged", "POST", base + "/publishers/mistralai/models/codestral:streamRawPredict", `{"model":"codestral","metadata":{"messages":[]},"prompt":"def","stream":true}`, `{"model":"codestral","metadata":{"messages":[]},"prompt":"def","stream":true}`},
		{"Mistral messages that is not an array is unchanged", "POST", base + "/publishers/mistralai/models/codestral:streamRawPredict", `{"model":"codestral","messages":{"role":"user"},"stream":true}`, `{"model":"codestral","messages":{"role":"user"},"stream":true}`},
		{"Mistral other method suffix is unchanged", "POST", base + "/publishers/mistralai/models/mistral-large:countTokens", chat, chat},
		{"publisher Responses API is unchanged", "POST", base + "/publishers/openai/v1/responses", `{"model":"m","input":"hi","stream":true}`, `{"model":"m","input":"hi","stream":true}`},
		{"Anthropic publisher is unchanged", "POST", base + "/publishers/anthropic/models/claude:streamRawPredict", chat, chat},
		{"Gemini publisher is unchanged", "POST", base + "/publishers/google/models/gemini-2.5-flash:streamGenerateContent", `{"contents":[],"stream":true}`, `{"contents":[],"stream":true}`},
		{"GET is unchanged", "GET", base + "/endpoints/openapi/chat/completions", chat, chat},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := []byte(tt.body)
			got, changed := vertexPassthroughStreamBody(tt.method, tt.path, in)
			if string(got) != tt.want {
				t.Fatalf("body:\ngot:  %s\nwant: %s", got, tt.want)
			}
			if wantChanged := tt.want != tt.body; changed != wantChanged {
				t.Fatalf("changed = %v, want %v", changed, wantChanged)
			}
			if string(in) != tt.body {
				t.Fatalf("the caller's body was modified in place: %s", in)
			}
		})
	}
}

// BenchmarkVertexPassthroughStreamBody measures the stream-usage check on a Vertex Mistral
// passthrough chat with a 1 MiB conversation. When the caller already asked for usage the body is
// returned as it is, so the body check must not copy the prompt: the 1 MiB case allocates the same
// as a two-word prompt (only the path classification allocates). The adds case shows the cost of
// adding stream_options, which builds the updated body once.
func BenchmarkVertexPassthroughStreamBody(b *testing.B) {
	const path = "/projects/p/locations/us-central1/publishers/mistralai/models/mistral-large:streamRawPredict"
	content := strings.Repeat("a", 1<<20)
	conversation := `{"model":"m","messages":[{"role":"user","content":"` + content + `"}],"stream":true`
	for name, body := range map[string][]byte{
		"usage_already_on_1MiB": []byte(conversation + `,"stream_options":{"include_usage":true}}`),
		"adds_usage_1MiB":       []byte(conversation + `}`),
		// The same check on a two-word prompt: what is left on the 1 MiB case is the path
		// classification, which does not grow with the body.
		"usage_already_on_small": []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":true}}`),
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, _ = vertexPassthroughStreamBody("POST", path, body)
			}
		})
	}
}

// A gs:// value Bifrost sends to Vertex in a request body (a fileUri merged from extra_params,
// an embedding or Veo input, a Veo or Imagen output folder, a field only extra_params name) is read
// or written by Vertex with the key's credentials, so it follows the key's bucket list: outside
// the list it is refused with a 403 before the request is sent; inside it, and on a key with no
// list, the body goes out unchanged.
func TestVertexSentBodyGCSReferencesFollowTheKeyBucketList(t *testing.T) {
	listed := schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{
		{BucketName: "team-files", Prefix: "uploads/"},
	}}}}

	// extra_params are merged into the body after the inliners have run, so the body that is
	// sent is checked again: a fileUri the merge adds is refused before Vertex is called, on
	// every path whose body is a Gemini request.
	t.Run("a fileUri added by extra_params is refused before the request is sent", func(t *testing.T) {
		const model = "gemini-2.5-flash"
		contents := []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"fileData": map[string]any{"mimeType": "application/pdf", "fileUri": "gs://other-bucket/secret.pdf"}},
		}}}
		text := "hi"
		role := schemas.ResponsesInputMessageRoleUser
		chatRequest := func(extra map[string]any) *schemas.BifrostChatRequest {
			return &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: model,
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}},
				Params: &schemas.ChatParameters{ExtraParams: extra}}
		}
		responsesRequest := func(extra map[string]any) *schemas.BifrostResponsesRequest {
			return &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: model,
				Input:  []schemas.ResponsesMessage{{Role: &role, Content: &schemas.ResponsesMessageContent{ContentStr: &text}}},
				Params: &schemas.ResponsesParameters{ExtraParams: extra}}
		}
		embeddingRequest := func(extra map[string]any) *schemas.BifrostEmbeddingRequest {
			return &schemas.BifrostEmbeddingRequest{Provider: schemas.Vertex, Model: "gemini-embedding-2-preview",
				Input:  []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &text}}}},
				Params: &schemas.EmbeddingParameters{ExtraParams: extra}}
		}
		noopPostHook := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			return result, err
		}
		drain := func(stream chan *schemas.BifrostStreamChunk) {
			for range stream {
			}
		}
		calls := map[string]func(*VertexProvider, *schemas.BifrostContext, schemas.Key, map[string]any) *schemas.BifrostError{
			"chat": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				_, bifrostErr := p.ChatCompletion(ctx, key, chatRequest(extra))
				return bifrostErr
			},
			"chat stream": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				stream, bifrostErr := p.ChatCompletionStream(ctx, noopPostHook, nil, key, chatRequest(extra))
				if stream != nil {
					drain(stream)
				}
				return bifrostErr
			},
			"responses": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				_, bifrostErr := p.Responses(ctx, key, responsesRequest(extra))
				return bifrostErr
			},
			"responses stream": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				stream, bifrostErr := p.ResponsesStream(ctx, noopPostHook, nil, key, responsesRequest(extra))
				if stream != nil {
					drain(stream)
				}
				return bifrostErr
			},
			"count tokens": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				_, bifrostErr := p.CountTokens(ctx, key, responsesRequest(extra))
				return bifrostErr
			},
			"embedding": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key, extra map[string]any) *schemas.BifrostError {
				_, bifrostErr := p.Embedding(ctx, key, embeddingRequest(extra))
				return bifrostErr
			},
		}
		for name, call := range calls {
			t.Run(name, func(t *testing.T) {
				var upstreamCalls atomic.Int32
				provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					upstreamCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				}))
				key.ID = "listed"
				key.VertexKeyConfig.BatchGCSConfig = listed.VertexKeyConfig.BatchGCSConfig
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

				extra := map[string]any{"contents": contents}
				if name == "embedding" {
					extra = map[string]any{"content": map[string]any{"parts": contents[0].(map[string]any)["parts"]}}
				}
				bifrostErr := call(provider, ctx, key, extra)
				if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
					t.Fatalf("expected the bucket list 403 for a fileUri merged from extra_params, got %+v", bifrostErr)
				}
				if got := upstreamCalls.Load(); got != 0 {
					t.Fatalf("the request was sent to Vertex %d times, want 0", got)
				}
			})
		}
	})

	// A gs:// media URL on a Gemini embedding is forwarded as fileData.fileUri, so it follows the
	// key's bucket list like a chat file block does.
	t.Run("a gs embedding input outside the bucket list is refused", func(t *testing.T) {
		var upstreamCalls atomic.Int32
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			upstreamCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = listed.VertexKeyConfig.BatchGCSConfig
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
		_, bifrostErr := provider.Embedding(ctx, key, &schemas.BifrostEmbeddingRequest{Provider: schemas.Vertex, Model: "gemini-embedding-2-preview",
			Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{
				{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: new("gs://other-bucket/secret.png")}},
			}}}})
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected the bucket list 403, got %+v", bifrostErr)
		}
		if got := upstreamCalls.Load(); got != 0 {
			t.Fatalf("the request was sent to Vertex %d times, want 0", got)
		}
	})

	// Every value that starts with gs:// in the body Bifrost sends is held to the bucket list,
	// whatever field carries it, because Vertex reads or writes such values with the key's
	// credentials: media inputs on multimodal embeddings and Veo, the output folder of a Veo or
	// Imagen job, an Interactions input, or a field only extra_params name.
	t.Run("every gs value in the sent body follows the bucket list", func(t *testing.T) {
		const veo, imagen = "veo-3.1-generate-preview", "imagen-4.0-generate-001"
		text := "hi"
		role := schemas.ResponsesInputMessageRoleUser
		nested := map[string]any{"x_custom": map[string]any{"deep": []any{map[string]any{"anything": "gs://other-bucket/a.bin"}}}}
		chatRequest := func(extra map[string]any) *schemas.BifrostChatRequest {
			return &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash",
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}},
				Params: &schemas.ChatParameters{ExtraParams: extra}}
		}
		videoRequest := func(input *schemas.VideoGenerationInput, extra map[string]any) *schemas.BifrostVideoGenerationRequest {
			return &schemas.BifrostVideoGenerationRequest{Provider: schemas.Vertex, Model: veo, Input: input,
				Params: &schemas.VideoGenerationParameters{ExtraParams: extra}}
		}
		type call func(*VertexProvider, *schemas.BifrostContext, schemas.Key) *schemas.BifrostError
		embed := func(url string) call {
			return func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				_, bifrostErr := p.Embedding(ctx, key, &schemas.BifrostEmbeddingRequest{Provider: schemas.Vertex, Model: "multimodalembedding@001",
					Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{
						{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: new(url)}},
					}}}})
				return bifrostErr
			}
		}
		video := func(input *schemas.VideoGenerationInput, extra map[string]any) call {
			return func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				_, bifrostErr := p.VideoGeneration(ctx, key, videoRequest(input, extra))
				return bifrostErr
			}
		}
		chat := func(extra map[string]any) call {
			return func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				_, bifrostErr := p.ChatCompletion(ctx, key, chatRequest(extra))
				return bifrostErr
			}
		}
		refused := map[string]call{
			"multimodalembedding image gcsUri": embed("gs://other-bucket/x.png"),
			"veo lastFrame gcsUri": video(&schemas.VideoGenerationInput{Prompt: "a cat"},
				map[string]any{"lastFrame": map[string]any{"gcsUri": "gs://other-bucket/x.png", "mimeType": "image/png"}}),
			"veo input video uri":         video(&schemas.VideoGenerationInput{Prompt: "a cat", VideoURI: new("gs://other-bucket/in.mp4")}, nil),
			"veo storageURI output":       video(&schemas.VideoGenerationInput{Prompt: "a cat"}, map[string]any{"storageURI": "gs://other-bucket/out/"}),
			"veo output inside a sibling": video(&schemas.VideoGenerationInput{Prompt: "a cat"}, map[string]any{"storageURI": "gs://team-files/uploads-archive"}),
			"imagen storageUri output": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				_, bifrostErr := p.ImageGeneration(ctx, key, &schemas.BifrostImageGenerationRequest{Provider: schemas.Vertex, Model: imagen,
					Input: &schemas.ImageGenerationInput{Prompt: "a cat"}, Params: &schemas.ImageGenerationParameters{ExtraParams: map[string]any{"storageUri": "gs://other-bucket/out/"}}})
				return bifrostErr
			},
			"interactions nested extra_params": func(p *VertexProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
				ctx.SetValue(schemas.BifrostContextKeyInteractionsAPI, true)
				_, bifrostErr := p.Responses(ctx, key, &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: "gemini-3.8-flash",
					Input:  []schemas.ResponsesMessage{{Role: &role, Content: &schemas.ResponsesMessageContent{ContentStr: &text}}},
					Params: &schemas.ResponsesParameters{ExtraParams: nested}})
				return bifrostErr
			},
			"chat nested unknown field": chat(nested),
			"chat upper-case scheme":    chat(map[string]any{"x_custom": "GS://other-bucket/a.bin"}),
		}
		for name, run := range refused {
			t.Run(name, func(t *testing.T) {
				var upstreamCalls atomic.Int32
				provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					upstreamCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				}))
				key.ID = "listed"
				key.VertexKeyConfig.BatchGCSConfig = listed.VertexKeyConfig.BatchGCSConfig
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
				bifrostErr := run(provider, ctx, key)
				if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
					t.Fatalf("expected the bucket list 403, got %+v", bifrostErr)
				}
				if got := upstreamCalls.Load(); got != 0 {
					t.Fatalf("the request was sent to Vertex %d times, want 0", got)
				}
			})
		}

		// paths names where a value must land in the sent body, unchanged. The Veo output folder
		// "uploads" sits inside the prefix "uploads/" only under the folder rule, so its arrival
		// shows the folder rule, not the object rule, was applied to it.
		sent := map[string]struct {
			listed bool
			run    call
			want   string
			paths  map[string]string
		}{
			"veo inputs and output inside the list": {true, video(&schemas.VideoGenerationInput{Prompt: "a cat"},
				map[string]any{"lastFrame": map[string]any{"gcsUri": "gs://team-files/uploads/frame.png", "mimeType": "image/png"}, "storageURI": "gs://team-files/uploads"}),
				"gs://team-files/uploads/frame.png", map[string]string{
					"instances.0.lastFrame.gcsUri": "gs://team-files/uploads/frame.png",
					"parameters.storageURI":        "gs://team-files/uploads",
				}},
			"multimodalembedding inside the list": {true, embed("gs://team-files/uploads/x.png"), "gs://team-files/uploads/x.png", nil},
			"a key with no bucket list":           {false, chat(nested), "gs://other-bucket/a.bin", nil},
		}
		for name, tc := range sent {
			t.Run(name, func(t *testing.T) {
				bodies := make(chan string, 1)
				provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					data, _ := io.ReadAll(r.Body)
					select {
					case bodies <- string(data):
					default:
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				}))
				if tc.listed {
					key.ID = "listed"
					key.VertexKeyConfig.BatchGCSConfig = listed.VertexKeyConfig.BatchGCSConfig
				}
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
				if bifrostErr := tc.run(provider, ctx, key); bifrostErr != nil && bifrostErr.StatusCode != nil && *bifrostErr.StatusCode == http.StatusForbidden {
					t.Fatalf("refused, want sent: %+v", bifrostErr.Error)
				}
				select {
				case body := <-bodies:
					if !strings.Contains(body, tc.want) {
						t.Fatalf("sent body %s does not carry %s unchanged", body, tc.want)
					}
					for path, want := range tc.paths {
						if got := gjson.Get(body, path).String(); got != want {
							t.Errorf("sent body %s = %q, want %q; body: %s", path, got, want, body)
						}
					}
				default:
					t.Fatal("the request never reached Vertex")
				}
			})
		}
	})
}

// A body sent as the caller wrote it that can spell a location but is not one JSON value (a byte
// order mark, binary, leading text) cannot be checked, so a key that checks locations refuses it
// with a 403 and a key that does not leaves it to Vertex. These are the rows Bedrock runs
// (TestBedrockRestrictedCallerBodiesThatAreNotJSON).
func TestVertexRestrictedCallerBodiesThatAreNotJSON(t *testing.T) {
	t.Parallel()
	listed := schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files"}}}}}
	const location = `{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"image/png","fileUri":"gs://caller-bucket/img.png"}}]}]}`
	for name, body := range map[string]string{
		"byte order mark": "\xef\xbb\xbf" + location,
		"binary":          "\x00\x01gs://caller-bucket/img.png\xff",
		"leading text":    "x" + location,
	} {
		refusal := sentBodyGCSRefusal(listed, []byte(body))
		if refusal == nil || refusal.StatusCode == nil || *refusal.StatusCode != http.StatusForbidden || !strings.Contains(refusal.Error.Message, "cannot be checked") {
			t.Errorf("%s: want a 403 that says the body cannot be checked, got %+v", name, refusal)
		}
		if refusal := sentBodyGCSRefusal(schemas.Key{}, []byte(body)); refusal != nil {
			t.Errorf("%s: a key with no list refused: %+v", name, refusal)
		}
	}
	if refusal := sentBodyGCSRefusal(listed, []byte("x{\"text\":\"no location\"}")); refusal != nil {
		t.Errorf("a body that cannot spell a location was refused: %+v", refusal)
	}
}

// The body walk is bounded: one level under the walker's depth limit still has every gs:// value
// checked, and one level over it is refused as unreadable rather than walked, for a body of any
// size. The old walk recursed once per level and took seconds on an 80 KB body.
func TestVertexBodyWalkIsBounded(t *testing.T) {
	t.Parallel()
	listed := schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files"}}}}}
	nest := func(depth int, uri string) []byte {
		return []byte(strings.Repeat("[", depth-1) + `{"fileUri":"` + uri + `"}` + strings.Repeat("]", depth-1))
	}
	if err := refuseRawBodyGCSReferences(listed, nest(127, "gs://team-files/a")); err != nil {
		t.Errorf("a listed location under the depth limit was refused: %v", err)
	}
	if err := refuseRawBodyGCSReferences(listed, nest(127, "gs://other/a")); err == nil {
		t.Error("an unlisted location under the depth limit was not refused")
	}
	for _, depth := range []int{129, 40000} {
		err := refuseRawBodyGCSReferences(listed, nest(depth, "gs://team-files/a"))
		if err == nil || !strings.Contains(err.Error(), "deeper than") {
			t.Errorf("depth %d: want refused as too deep, got %v", depth, err)
		}
	}
}

// Vertex reads a gs:// URI from the fields that name files, sources and output folders, never
// from text, a tool's arguments, result or schema, a response schema or caller-keyed labels, so
// a gs:// value in those is data and is not checked; the same unlisted URI in a field Vertex
// reads, or in a field only extra_params name, is still refused.
func TestVertexBodyCheckLeavesTextAndToolDataAlone(t *testing.T) {
	listed := schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files", Prefix: "uploads/"}}}}}
	const other = "gs://other-bucket/report.pdf"
	data := map[string]string{
		"a text part":                 `{"contents":[{"role":"user","parts":[{"text":"` + other + `"}]}]}`,
		"a function call's arguments": `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"` + other + `"}}}]}]}`,
		"a function response":         `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"source":"` + other + `"}}}]}]}`,
		"a tool's parameter schema":   `{"tools":[{"functionDeclarations":[{"name":"read","parameters":{"type":"object","properties":{"path":{"type":"string","default":"` + other + `"}}}}]}]}`,
		"a tool's JSON schema":        `{"tools":[{"functionDeclarations":[{"name":"read","parametersJsonSchema":{"examples":["` + other + `"]}}]}]}`,
		"a response schema":           `{"generationConfig":{"responseSchema":{"type":"string","enum":["` + other + `"]}}}`,
		"a response JSON schema":      `{"generationConfig":{"responseJsonSchema":{"const":"` + other + `"}}}`,
		"labels":                      `{"labels":{"source":"` + other + `"},"contents":[]}`,
		"an Anthropic text block":     `{"anthropic_version":"vertex-2023-10-16","messages":[{"role":"user","content":[{"type":"text","text":"` + other + `"}]}]}`,
		"an Anthropic tool input":     `{"anthropic_version":"vertex-2023-10-16","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"read","input":{"path":"` + other + `"}}]}]}`,
		"an Anthropic tool schema":    `{"anthropic_version":"vertex-2023-10-16","tools":[{"name":"read","input_schema":{"type":"object","default":"` + other + `"}}],"messages":[]}`,
		"an Imagen or Veo prompt":     `{"instances":[{"prompt":"` + other + `"}]}`,
	}
	for name, body := range data {
		if err := refuseRawBodyGCSReferences(listed, []byte(body)); err != nil {
			t.Errorf("%s: refused a gs:// value Vertex never reads: %v", name, err)
		}
	}
	read := map[string]string{
		"a fileUri":                       `{"contents":[{"role":"user","parts":[{"text":"hi"},{"fileData":{"mimeType":"application/pdf","fileUri":"` + other + `"}}]}]}`,
		"an Imagen or Veo output folder":  `{"instances":[{"prompt":"a cat"}],"parameters":{"storageUri":"gs://other-bucket/out/"}}`,
		"a Veo input image":               `{"instances":[{"prompt":"a cat","image":{"gcsUri":"` + other + `","mimeType":"image/png"}}]}`,
		"a field only extra_params name":  `{"contents":[],"my_output":"` + other + `"}`,
		"a file part next to tool data":   `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"ok":true}}},{"fileData":{"fileUri":"` + other + `"}}]}]}`,
		"an Anthropic image URL source":   `{"anthropic_version":"vertex-2023-10-16","messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"` + other + `"}}]}]}`,
		"a document inside a tool result": `{"anthropic_version":"vertex-2023-10-16","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"document","source":{"type":"url","url":"` + other + `"}}]}]}]}`,
	}
	for name, body := range read {
		if err := refuseRawBodyGCSReferences(listed, []byte(body)); err == nil {
			t.Errorf("%s: an unlisted gs:// location Vertex reads was not refused", name)
		}
	}
}

// BenchmarkVertexBodyGCSCheck measures the body check on a key that lists buckets: a flat body
// with gs:// parts, one at the depth limit, and an 80 KB body nested past it (refused).
func BenchmarkVertexBodyGCSCheck(b *testing.B) {
	listed := schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files"}}}}}
	parts := strings.Repeat(`{"fileData":{"mimeType":"image/png","fileUri":"gs://team-files/a.png"}},{"text":"words words words"},`, 100)
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"flat, 100 gs parts", []byte(`{"contents":[{"role":"user","parts":[` + parts + `{"text":"end"}]}]}`)},
		{"at the depth limit", []byte(strings.Repeat("[", 127) + `{"fileUri":"gs://team-files/a"}` + strings.Repeat("]", 127))},
		{"80 KB nested past the limit", []byte(strings.Repeat("[", 40000) + `"gs://team-files/a"` + strings.Repeat("]", 40000))},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = refuseRawBodyGCSReferences(listed, tc.body)
			}
		})
	}
}

// TestVertexSentBodyIsCheckedForEveryModelFamily: the body Bifrost builds is checked against the
// key's bucket list whatever the model family, so a gs:// value merged from extra_params into a
// Claude or OpenAI-shaped body is refused on a key that does not list its bucket, and a chat gets
// the same answer unary and streamed, on a publisher model and on an endpoint alike.
func TestVertexSentBodyIsCheckedForEveryModelFamily(t *testing.T) {
	t.Parallel()
	extra := map[string]any{"metadata": map[string]any{"source": "gs://other/x.png"}}
	passCtx := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
		return ctx
	}
	sends := map[string]func(p *VertexProvider, key schemas.Key) *schemas.BifrostError{
		"responses, claude": func(p *VertexProvider, key schemas.Key) *schemas.BifrostError {
			_, err := p.Responses(passCtx(), key, &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: "claude-sonnet-4-5",
				Input:  []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
				Params: &schemas.ResponsesParameters{ExtraParams: extra}})
			return err
		},
		"count tokens, claude": func(p *VertexProvider, key schemas.Key) *schemas.BifrostError {
			_, err := p.CountTokens(passCtx(), key, &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: "claude-sonnet-4-5",
				Input:  []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
				Params: &schemas.ResponsesParameters{ExtraParams: extra}})
			return err
		},
	}
	for _, model := range []string{"mistral-large-2411", "claude-sonnet-4-5", "endpoint"} {
		chat := func() (*schemas.BifrostContext, *schemas.BifrostChatRequest) {
			ctx := passCtx()
			if model == "endpoint" {
				ctx = withVertexEndpoint(ctx)
			}
			return ctx, &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: model,
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
				Params: &schemas.ChatParameters{ExtraParams: extra}}
		}
		sends["chat, "+model] = func(p *VertexProvider, key schemas.Key) *schemas.BifrostError {
			ctx, req := chat()
			_, err := p.ChatCompletion(ctx, key, req)
			return err
		}
		sends["chat stream, "+model] = func(p *VertexProvider, key schemas.Key) *schemas.BifrostError {
			ctx, req := chat()
			_, err := p.ChatCompletionStream(ctx, func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return r, e
			}, nil, key, req)
			return err
		}
	}
	for name, send := range sends {
		t.Run(name, func(t *testing.T) {
			provider, key, calls := newVertexRecordingTestProvider(t, "us-central1", http.StatusOK, `{}`)
			provider.streamingClient = provider.client
			key.VertexKeyConfig.BatchGCSConfig = &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files"}}}
			if bifrostErr := send(provider, key); bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
				t.Errorf("want a 403 for a merged gs:// value outside the list, got %+v", bifrostErr)
			}
			select {
			case call := <-calls:
				t.Errorf("the body reached Vertex: %s", call.body)
			default:
			}
		})
	}
}

// BatchResults reads a job's output only from a location the key lists, and keeps the bucket
// refusal's 403 when another key in the pool cannot find the job.
func TestVertexBatchResultsFollowTheKeyBucketList(t *testing.T) {
	listed := func() schemas.Key {
		return schemas.Key{ID: "listed", VertexKeyConfig: &schemas.VertexKeyConfig{BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{
			{BucketName: "team-files", Prefix: "uploads/"},
			{BucketName: "team-open"},
		}}}}
	}

	t.Run("results are read only from an output the key lists", func(t *testing.T) {
		var storageCalls atomic.Int32
		jobOutput := atomic.Value{}
		jobOutput.Store("gs://other-bucket/out/prediction-1")
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "batchPredictionJobs") {
				_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"` + jobOutput.Load().(string) + `"}}`))
				return
			}
			storageCalls.Add(1)
			_, _ = w.Write([]byte(`{"items":[]}`))
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

		_, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"})
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected a 403 for a job whose output is outside the bucket list, got %+v", bifrostErr)
		}
		if calls := storageCalls.Load(); calls != 0 {
			t.Fatalf("the output outside the bucket list was read with the key's credentials (%d storage requests)", calls)
		}

		jobOutput.Store("gs://team-files/uploads/out/prediction-1")
		if _, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"}); bifrostErr != nil {
			t.Fatalf("results inside the bucket list are still read: %+v", bifrostErr.Error)
		}
		if calls := storageCalls.Load(); calls == 0 {
			t.Fatal("expected the listed output to be read")
		}
	})
	t.Run("a listed object outside the key's prefix is not read", func(t *testing.T) {
		var downloads atomic.Int32
		var listedPrefix atomic.Value
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(r.URL.Path, "batchPredictionJobs"):
				_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"gs://team-files/uploads//"}}`))
			case r.URL.Query().Get("alt") == "media":
				downloads.Add(1)
				_, _ = w.Write([]byte(`{"response":{"candidates":[]}}`))
			default:
				listedPrefix.Store(r.URL.Query().Get("prefix"))
				_, _ = w.Write([]byte(`{"items":[{"name":"uploads/other/predictions-0.jsonl"}]}`))
			}
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files", Prefix: "uploads//"}}}
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

		resp, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %+v", bifrostErr.Error)
		}
		if got, _ := listedPrefix.Load().(string); got != "uploads//" {
			t.Fatalf("the listing was asked for under %q, want the job's own directory %q", got, "uploads//")
		}
		if got := downloads.Load(); got != 0 {
			t.Fatalf("an object outside the key's prefix was downloaded (%d reads)", got)
		}
		if len(resp.Results) != 0 {
			t.Fatalf("results from outside the key's prefix were returned: %+v", resp.Results)
		}
	})
	// A GCS object name may begin with a slash, so a job directory of "/jobs/7" is listed under
	// "/jobs/7/", never "jobs/7/" (another directory). A whole-bucket output lists from the root.
	t.Run("the listing keeps the job directory as Vertex reports it", func(t *testing.T) {
		for output, want := range map[string]string{
			"gs://team-open//jobs/7":  "/jobs/7/",
			"gs://team-open//jobs/7/": "/jobs/7/",
			"gs://team-open/jobs/7":   "jobs/7/",
			"gs://team-open/":         "",
		} {
			var listedPrefix atomic.Value
			provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "batchPredictionJobs"):
					_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"` + output + `"}}`))
				default:
					listedPrefix.Store(r.URL.Query().Get("prefix"))
					_, _ = w.Write([]byte(`{"items":[]}`))
				}
			}))
			key.ID = "listed"
			key.VertexKeyConfig.BatchGCSConfig = &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-open"}}}
			ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			if _, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"}); bifrostErr != nil {
				t.Fatalf("%s: unexpected error: %+v", output, bifrostErr.Error)
			}
			if got, _ := listedPrefix.Load().(string); got != want {
				t.Errorf("%s: the listing was asked for under %q, want %q", output, got, want)
			}
		}
	})
	t.Run("the bucket refusal is kept when a later key cannot find the job", func(t *testing.T) {
		var otherLookups atomic.Int32
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "project-other") {
				otherLookups.Add(1)
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"message":"job not found","status":"NOT_FOUND"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"gs://other-bucket/out/prediction-1"}}`))
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
		other := schemas.Key{ID: "other-project", Value: key.Value, VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar("project-other"), Region: key.VertexKeyConfig.Region, AuthCredentials: *schemas.NewSecretVar("other-credentials"),
		}}
		provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(other)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

		_, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key, other}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"})
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected the bucket list 403, got %+v", bifrostErr)
		}
		// The 403 alone would also come from stopping at the first key's refusal.
		if got := otherLookups.Load(); got != 1 {
			t.Fatalf("the second key looked the job up %d times, want 1: every key is tried before the refusal is returned", got)
		}
	})
	t.Run("a later key's read failure is returned ahead of the bucket refusal", func(t *testing.T) {
		provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(r.URL.Path, "project-other"):
				_, _ = w.Write([]byte(`{"name":"projects/project-other/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"gs://team-files/uploads/out/prediction-1"}}`))
			case strings.Contains(r.URL.Path, "batchPredictionJobs"):
				_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"gs://other-bucket/out/prediction-1"}}`))
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":503,"message":"backend unavailable"}}`))
			}
		}))
		key.ID = "listed"
		key.VertexKeyConfig.BatchGCSConfig = listed().VertexKeyConfig.BatchGCSConfig
		other := schemas.Key{ID: "other-project", Value: key.Value, VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar("project-other"), Region: key.VertexKeyConfig.Region, AuthCredentials: *schemas.NewSecretVar("other-credentials"),
			BatchGCSConfig: listed().VertexKeyConfig.BatchGCSConfig,
		}}
		provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(other)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

		_, bifrostErr := provider.BatchResults(ctx, []schemas.Key{key, other}, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"})
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected the storage 503 from the key that may read the output, got %+v", bifrostErr)
		}
	})
}

// withVertexEndpoint routes ctx to an OpenAI-chat Vertex endpoint, as an alias that names one does.
func withVertexEndpoint(ctx *schemas.BifrostContext) *schemas.BifrostContext {
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Config: &schemas.AliasConfig{VertexAliasCfg: &schemas.VertexAliasCfg{
		VertexEndpoint: &schemas.VertexEndpoint{EndpointID: "2222", Format: schemas.VertexEndpointOpenAIChat}}}})
	return ctx
}

// vertexRecordedCall is what one request carried to Vertex.
type vertexRecordedCall struct{ host, path, query, auth, userProject, body string }

// newVertexRecordingTestProvider returns a provider whose requests reach handler
// whatever host they name, and a key in region carrying both an API key and
// credentials whose token source is a fixed token. Each request is recorded on
// the returned channel.
func newVertexRecordingTestProvider(t *testing.T, region string, status int, answer string) (*VertexProvider, schemas.Key, chan vertexRecordedCall) {
	t.Helper()
	calls := make(chan vertexRecordedCall, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		calls <- vertexRecordedCall{r.Host, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("X-Goog-User-Project"), string(raw)}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-request-id", "vertex-request-1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(string) (net.Conn, error) { return net.Dial("tcp", server.Listener.Addr().String()) }
	provider.client = &fasthttp.Client{Dial: dial, TLSConfig: &tls.Config{InsecureSkipVerify: true}}

	key := schemas.Key{Value: *schemas.NewSecretVar("must-not-send-api-key"), VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("test-project"),
		Region:          *schemas.NewSecretVar(region),
		AuthCredentials: *schemas.NewSecretVar(`{"type":"service_account"}`),
	}}
	provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	return provider, key, calls
}

// restrictedVertexCtx returns a context carrying the storage restriction governance sets for a
// virtual-key caller.
func restrictedVertexCtx(t testing.TB) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Cleanup(ctx.Cancel)
	ctx.RestrictCallerStorageLocations()
	return ctx
}

// vertexStorageServer answers every Vertex and Cloud Storage call with 404 and records the key that
// sent each one (by its bearer token), so a test can prove which key reached Google, or that none
// did. A batch job read answers with a succeeded job whose output is jobOutput; it names a job ID,
// not a storage location, and is how BatchResults learns the location, so it is not recorded.
type vertexStorageServer struct {
	provider  *VertexProvider
	mu        sync.Mutex
	senders   []string
	jobOutput atomic.Value
}

// newVertexStorageServer starts the recording server and a provider pointed at it.
func newVertexStorageServer(t *testing.T) *vertexStorageServer {
	t.Helper()
	rec := &vertexStorageServer{}
	rec.jobOutput.Store("")
	rec.provider, _ = vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "batchPredictionJobs/") {
			_, _ = w.Write([]byte(`{"name":"projects/project-123/locations/us-west1/batchPredictionJobs/1","state":"JOB_STATE_SUCCEEDED","outputInfo":{"gcsOutputDirectory":"` + rec.jobOutput.Load().(string) + `"}}`))
			return
		}
		rec.mu.Lock()
		sender := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer token-")
		if sender == "" {
			sender = "<no token>"
		}
		rec.senders = append(rec.senders, sender)
		rec.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found","status":"NOT_FOUND"}}`))
	}))
	return rec
}

// calls returns the IDs of the keys that sent each request so far.
func (r *vertexStorageServer) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.senders...)
}

// vertexStorageKey returns a service-account key named id whose token identifies it to the recording
// server, with a batch_gcs_config decoded from configJSON the way a stored key is, so fields such as
// allow_any_bucket travel by their wire name. An empty configJSON leaves the key with no config.
func vertexStorageKey(t *testing.T, rec *vertexStorageServer, id, configJSON string) schemas.Key {
	t.Helper()
	key := schemas.Key{ID: id, Value: *schemas.NewSecretVar("must-not-use-api-key"), VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID: *schemas.NewSecretVar("project-123"), Region: *schemas.NewSecretVar("us-west1"),
		AuthCredentials: *schemas.NewSecretVar("credentials-" + id),
	}}
	if configJSON != "" {
		var cfg schemas.BatchGCSConfig
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			t.Fatal(err)
		}
		key.VertexKeyConfig.BatchGCSConfig = &cfg
	}
	rec.provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token-" + id}))
	return key
}

// vertexStorageOp runs one Vertex operation that names a caller location in bucket with keys.
type vertexStorageOp struct {
	name string
	run  func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError
}

// vertexStorageOps covers every Vertex operation that reads or writes a caller-named Cloud Storage
// location with the key's credentials and checks it: the five file operations, a batch job's input
// and output, its inline records, its results, a gs:// source Bifrost reads for a Claude model, a
// gs:// reference forwarded to Gemini (chat, Responses, count tokens, embedding), a Veo or Imagen
// output folder and cached content. TestVertexStorageOpsCoverEveryOperation keeps it in step with
// the provider.
func vertexStorageOps() []vertexStorageOp {
	text := "hi"
	role := schemas.ResponsesInputMessageRoleUser
	gsFileChat := func(model, bucket string) *schemas.BifrostChatRequest {
		fileURL := "gs://" + bucket + "/uploads/report.pdf"
		return &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: model, Input: []schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: &text},
				{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{FileURL: &fileURL}},
			}},
		}}}
	}
	gsFileResponses := func(bucket string) *schemas.BifrostResponsesRequest {
		fileURL := "gs://" + bucket + "/uploads/report.pdf"
		return &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash", Input: []schemas.ResponsesMessage{{Role: &role,
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesInputMessageContentBlockTypeFile,
				ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &fileURL}}}}}}}
	}
	model := "gemini-2.5-flash"
	return []vertexStorageOp{
		{"file upload", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.FileUpload(ctx, keys[0], &schemas.BifrostFileUploadRequest{
				Provider: schemas.Vertex, Filename: "a.jsonl", File: []byte("{}"),
				StorageConfig: &schemas.FileStorageConfig{GCS: &schemas.GCSStorageConfig{Bucket: bucket, Prefix: "uploads/"}},
			})
			return err
		}},
		{"file list", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.FileList(ctx, keys, &schemas.BifrostFileListRequest{
				Provider:      schemas.Vertex,
				StorageConfig: &schemas.FileStorageConfig{GCS: &schemas.GCSStorageConfig{Bucket: bucket, Prefix: "uploads/"}},
			})
			return err
		}},
		{"file retrieve", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.FileRetrieve(ctx, keys, &schemas.BifrostFileRetrieveRequest{Provider: schemas.Vertex, FileID: "gs://" + bucket + "/uploads/a.jsonl"})
			return err
		}},
		{"file delete", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.FileDelete(ctx, keys, &schemas.BifrostFileDeleteRequest{Provider: schemas.Vertex, FileID: "gs://" + bucket + "/uploads/a.jsonl"})
			return err
		}},
		{"file content", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.FileContent(ctx, keys, &schemas.BifrostFileContentRequest{Provider: schemas.Vertex, FileID: "gs://" + bucket + "/uploads/a.jsonl"})
			return err
		}},
		{"batch input and output", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.BatchCreate(ctx, keys[0], &schemas.BifrostBatchCreateRequest{
				Provider: schemas.Vertex, Model: &model, InputFileID: "gs://" + bucket + "/uploads/in.jsonl",
				OutputFolder: &schemas.BatchOutputFolder{URL: "gs://" + bucket + "/uploads/out/"},
			})
			return err
		}},
		{"inline batch", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.BatchCreate(ctx, keys[0], &schemas.BifrostBatchCreateRequest{
				Provider: schemas.Vertex, Model: &model, OutputFolder: &schemas.BatchOutputFolder{URL: "gs://" + bucket + "/uploads/out/"},
				Requests: []schemas.BatchRequestItem{{CustomID: "r", Body: map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}}}}}},
			})
			return err
		}},
		{"batch results", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			rec.jobOutput.Store("gs://" + bucket + "/uploads/out/prediction-1")
			_, err := rec.provider.BatchResults(ctx, keys, &schemas.BifrostBatchResultsRequest{Provider: schemas.Vertex, BatchID: "1"})
			return err
		}},
		{"claude gs source read by Bifrost", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.ChatCompletion(ctx, keys[0], gsFileChat("claude-sonnet-4-5", bucket))
			return err
		}},
		{"gemini chat fileUri", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.ChatCompletion(ctx, keys[0], gsFileChat("gemini-2.5-flash", bucket))
			return err
		}},
		{"gemini responses fileUri", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.Responses(ctx, keys[0], gsFileResponses(bucket))
			return err
		}},
		{"gemini count tokens fileUri", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.CountTokens(ctx, keys[0], gsFileResponses(bucket))
			return err
		}},
		{"multimodal embedding gcsUri", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := rec.provider.Embedding(ctx, keys[0], &schemas.BifrostEmbeddingRequest{Provider: schemas.Vertex, Model: "multimodalembedding@001",
				Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{
					{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: new("gs://" + bucket + "/uploads/x.png")}},
				}}}})
			return err
		}},
		{"veo output folder", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
			_, err := rec.provider.VideoGeneration(ctx, keys[0], &schemas.BifrostVideoGenerationRequest{Provider: schemas.Vertex, Model: "veo-3.1-generate-preview",
				Input:  &schemas.VideoGenerationInput{Prompt: "a cat"},
				Params: &schemas.VideoGenerationParameters{ExtraParams: map[string]any{"storageURI": "gs://" + bucket + "/uploads/out/"}}})
			return err
		}},
		{"imagen output folder", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
			_, err := rec.provider.ImageGeneration(ctx, keys[0], &schemas.BifrostImageGenerationRequest{Provider: schemas.Vertex, Model: "imagen-4.0-generate-001",
				Input:  &schemas.ImageGenerationInput{Prompt: "a cat"},
				Params: &schemas.ImageGenerationParameters{ExtraParams: map[string]any{"storageUri": "gs://" + bucket + "/uploads/out/"}}})
			return err
		}},
		{"cached content fileUri", func(ctx *schemas.BifrostContext, rec *vertexStorageServer, keys []schemas.Key, bucket string) *schemas.BifrostError {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true) // the raw body is what is sent
			_, err := rec.provider.CachedContentCreate(ctx, keys[0], &schemas.BifrostCachedContentCreateRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash",
				RawRequestBody: []byte(`{"model":"gemini-2.5-flash","contents":[{"role":"user","parts":[{"fileData":{"mimeType":"application/pdf","fileUri":"gs://` + bucket + `/uploads/report.pdf"}}]}]}`)})
			return err
		}},
	}
}

// requireVertexStorageRefusal asserts a 403 that names the bucket and both ways an operator can allow it.
func requireVertexStorageRefusal(t *testing.T, bifrostErr *schemas.BifrostError, bucket string) {
	t.Helper()
	if bifrostErr == nil {
		t.Fatal("a restricted caller reached a bucket the key does not allow")
	}
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
		t.Fatalf("expected status 403, got %v (error: %+v)", bifrostErr.StatusCode, bifrostErr.Error)
	}
	msg := ""
	if bifrostErr.Error != nil {
		msg = bifrostErr.Error.Message
	}
	for _, want := range []string{bucket, "batch_gcs_config.buckets", "batch_gcs_config.allow_any_bucket"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal %q does not name %q", msg, want)
		}
	}
}

// notVertexStorageRefusal reports whether bifrostErr is anything but the 403 the bucket check returns.
func notVertexStorageRefusal(bifrostErr *schemas.BifrostError) bool {
	return bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden
}

// A virtual-key caller (the restriction flag governance sets from a settled grant) may name only the
// Cloud Storage locations a Vertex key allows. A key with no bucket list allows none of them unless it
// sets allow_any_bucket; allow_any_bucket never widens a key that lists buckets; a caller with no
// virtual key keeps reaching any bucket on a key with no list.
func TestVertexRestrictedCallerStorageLocations(t *testing.T) {
	const callerBucket = "caller-bucket"
	for _, op := range vertexStorageOps() {
		t.Run(op.name, func(t *testing.T) {
			t.Run("restricted caller, key lists no bucket, no opt-out: 403 before Google", func(t *testing.T) {
				for name, cfg := range map[string]string{"no batch_gcs_config": "", "empty bucket list": `{"buckets":[]}`, "opt-out false": `{"allow_any_bucket":false}`} {
					t.Run(name, func(t *testing.T) {
						rec := newVertexStorageServer(t)
						key := vertexStorageKey(t, rec, "open", cfg)
						requireVertexStorageRefusal(t, op.run(restrictedVertexCtx(t), rec, []schemas.Key{key}, callerBucket), callerBucket)
						if calls := rec.calls(); len(calls) != 0 {
							t.Errorf("a refused location was sent to Google by %v", calls)
						}
					})
				}
			})
			t.Run("restricted caller, key lists no bucket, allow_any_bucket: allowed", func(t *testing.T) {
				rec := newVertexStorageServer(t)
				key := vertexStorageKey(t, rec, "opt-out", `{"allow_any_bucket":true}`)
				bifrostErr := op.run(restrictedVertexCtx(t), rec, []schemas.Key{key}, callerBucket)
				if !notVertexStorageRefusal(bifrostErr) {
					t.Errorf("the opt-out key was refused: %+v", bifrostErr.Error)
				}
				if len(rec.calls()) == 0 {
					t.Error("the opt-out key never reached Google")
				}
			})
			t.Run("restricted caller, listed bucket and prefix must match", func(t *testing.T) {
				for _, optOut := range []string{"false", "true"} {
					rec := newVertexStorageServer(t)
					key := vertexStorageKey(t, rec, "listed", `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}],"allow_any_bucket":`+optOut+`}`)
					requireVertexStorageRefusal(t, op.run(restrictedVertexCtx(t), rec, []schemas.Key{key}, callerBucket), callerBucket)
					if calls := rec.calls(); len(calls) != 0 {
						t.Errorf("allow_any_bucket=%s: an unlisted bucket was sent to Google by %v", optOut, calls)
					}
					bifrostErr := op.run(restrictedVertexCtx(t), rec, []schemas.Key{key}, "team-files")
					if !notVertexStorageRefusal(bifrostErr) {
						t.Errorf("the listed bucket and prefix were refused: %+v", bifrostErr.Error)
					}
					if len(rec.calls()) == 0 {
						t.Error("the listed bucket never reached Google")
					}
				}
			})
			t.Run("unrestricted caller, key lists no bucket: allowed", func(t *testing.T) {
				for name, ctxFn := range map[string]func() *schemas.BifrostContext{
					"no flag": func() *schemas.BifrostContext { return schemas.NewBifrostContext(t.Context(), schemas.NoDeadline) },
					"flag false": func() *schemas.BifrostContext {
						c := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
						c.SetValue(schemas.BifrostContextKeyRestrictCallerStorageLocations, false)
						return c
					},
					// The raw x-bf-vk value is not a settled grant: only governance's flag restricts.
					"raw virtual key header only": func() *schemas.BifrostContext {
						c := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
						c.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-unresolved")
						return c
					},
				} {
					t.Run(name, func(t *testing.T) {
						rec := newVertexStorageServer(t)
						key := vertexStorageKey(t, rec, "open", "")
						bifrostErr := op.run(ctxFn(), rec, []schemas.Key{key}, callerBucket)
						if !notVertexStorageRefusal(bifrostErr) {
							t.Errorf("an unrestricted caller was refused: %+v", bifrostErr.Error)
						}
						if len(rec.calls()) == 0 {
							t.Error("an unrestricted caller never reached Google")
						}
					})
				}
			})
		})
	}
}

// An inline batch record that names a location is read by Vertex with the key's credentials, so a
// restricted caller's record is held to the same rule as the job's output.
func TestVertexRestrictedCallerInlineBatchRecords(t *testing.T) {
	model := "gemini-2.5-flash"
	record := func(bucket string) []schemas.BatchRequestItem {
		return []schemas.BatchRequestItem{{CustomID: "r", Body: map[string]any{"contents": []any{map[string]any{"role": "user",
			"parts": []any{map[string]any{"fileData": map[string]any{"mimeType": "application/pdf", "fileUri": "gs://" + bucket + "/uploads/a.pdf"}}}}}}}}
	}
	rec := newVertexStorageServer(t)
	key := vertexStorageKey(t, rec, "listed", `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`)
	_, bifrostErr := rec.provider.BatchCreate(restrictedVertexCtx(t), key, &schemas.BifrostBatchCreateRequest{Provider: schemas.Vertex, Model: &model,
		OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"}, Requests: record("caller-bucket")})
	requireVertexStorageRefusal(t, bifrostErr, "caller-bucket")
	if calls := rec.calls(); len(calls) != 0 {
		t.Errorf("a record naming an unlisted bucket was uploaded by %v", calls)
	}
}

// When several keys serve a file operation, a restricted caller's location is read only by keys that
// allow it: a key with no bucket list and no opt-out is skipped, never tried first.
func TestVertexRestrictedCallerLocationIsReadOnlyByAKeyThatAllowsIt(t *testing.T) {
	for _, op := range vertexStorageOps() {
		switch op.name {
		case "file list", "file retrieve", "file delete", "file content", "batch results":
		default:
			continue
		}
		t.Run(op.name, func(t *testing.T) {
			rec := newVertexStorageServer(t)
			keys := []schemas.Key{
				vertexStorageKey(t, rec, "open", ""),
				vertexStorageKey(t, rec, "listed", `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`),
			}
			bifrostErr := op.run(restrictedVertexCtx(t), rec, keys, "team-files")
			if !notVertexStorageRefusal(bifrostErr) {
				t.Errorf("the listed bucket was refused: %+v", bifrostErr.Error)
			}
			if calls := rec.calls(); len(calls) == 0 || slices.ContainsFunc(calls, func(sender string) bool { return sender != "listed" }) {
				t.Errorf("want every request sent by the listed key, got senders %v", calls)
			}
		})
	}
}

// The restriction follows the request into contexts derived from it, so a retry or a fallback attempt
// built on a child context is held to the same bucket rule.
func TestVertexRestrictedCallerStorageSurvivesDerivedContexts(t *testing.T) {
	rec := newVertexStorageServer(t)
	key := vertexStorageKey(t, rec, "open", "")
	derived := schemas.NewBifrostContext(restrictedVertexCtx(t), schemas.NoDeadline)
	t.Cleanup(derived.Cancel)
	_, bifrostErr := rec.provider.FileContent(derived, []schemas.Key{key}, &schemas.BifrostFileContentRequest{Provider: schemas.Vertex, FileID: "gs://caller-bucket/a.jsonl"})
	requireVertexStorageRefusal(t, bifrostErr, "caller-bucket")
	if calls := rec.calls(); len(calls) != 0 {
		t.Errorf("a derived context's request reached Google by %v", calls)
	}
}

// A raw body is sent as written, so every spelling of a gs:// location in it is held to the rule for
// a restricted caller: any letter case and JSON's escaped slashes and letters.
func TestVertexRestrictedCallerRawBodySpellingsOfGCSLocation(t *testing.T) {
	for name, uri := range map[string]string{
		"plain":           `gs://caller-bucket/uploads/a.pdf`,
		"upper-case":      `GS://caller-bucket/uploads/a.pdf`,
		"escaped slashes": `gs:\/\/caller-bucket\/uploads\/a.pdf`,
		"unicode escapes": `\u0067s://caller-bucket/uploads/a.pdf`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := newVertexStorageServer(t)
			key := vertexStorageKey(t, rec, "open", "")
			ctx := restrictedVertexCtx(t)
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			body := `{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"application/pdf","fileUri":"` + uri + `"}}]}]}`
			_, bifrostErr := rec.provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash", RawRequestBody: []byte(body)})
			requireVertexStorageRefusal(t, bifrostErr, "caller-bucket")
			if calls := rec.calls(); len(calls) != 0 {
				t.Errorf("a raw body naming an unlisted bucket was sent to Google by %v", calls)
			}
		})
	}
}

// A request that names no storage location is never refused and reaches Google as before, for a
// restricted caller on a key with no bucket list.
func TestVertexRestrictedCallerWithoutStorageLocationIsUnchanged(t *testing.T) {
	text := "hi"
	rec := newVertexStorageServer(t)
	key := vertexStorageKey(t, rec, "open", "")
	_, bifrostErr := rec.provider.ChatCompletion(restrictedVertexCtx(t), key, &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}}})
	if !notVertexStorageRefusal(bifrostErr) {
		t.Errorf("a request naming no storage location was refused: %+v", bifrostErr.Error)
	}
	if len(rec.calls()) != 1 {
		t.Errorf("want one request to Google, got %v", rec.calls())
	}
}

// The raw /vertex passthrough forwards the caller's body as written and is not checked against the
// key, for a restricted caller too, as the provider docs state.
func TestVertexPassthroughIsNotCheckedForARestrictedCaller(t *testing.T) {
	rec := newVertexStorageServer(t)
	key := vertexStorageKey(t, rec, "open", "")
	_, bifrostErr := rec.provider.Passthrough(restrictedVertexCtx(t), key, &schemas.BifrostPassthroughRequest{
		Method: http.MethodPost, Path: "/projects/project-123/locations/us-west1/publishers/google/models/gemini-2.5-flash:generateContent",
		Body:        []byte(`{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"application/pdf","fileUri":"gs://caller-bucket/uploads/report.pdf"}}]}]}`),
		SafeHeaders: map[string]string{"Content-Type": "application/json"},
	})
	if !notVertexStorageRefusal(bifrostErr) {
		t.Errorf("the passthrough was refused: %+v", bifrostErr.Error)
	}
	if len(rec.calls()) != 1 {
		t.Errorf("want one request to Google, got %v", rec.calls())
	}
}

// TestVertexStorageOpsCoverEveryOperation keeps vertexStorageOps in step with the provider: every
// exported VertexProvider method is either an operation that can name a Cloud Storage location
// (and so has a row in the table) or is listed here with why it has none. A method added later
// fails until it is classified.
func TestVertexStorageOpsCoverEveryOperation(t *testing.T) {
	covered := map[string]string{
		"FileUpload": "file upload", "FileList": "file list", "FileRetrieve": "file retrieve", "FileDelete": "file delete", "FileContent": "file content",
		"BatchCreate": "batch input and output", "BatchResults": "batch results",
		"ChatCompletion": "gemini chat fileUri", "Responses": "gemini responses fileUri", "CountTokens": "gemini count tokens fileUri",
		"Embedding": "multimodal embedding gcsUri", "VideoGeneration": "veo output folder", "ImageGeneration": "imagen output folder",
		"CachedContentCreate": "cached content fileUri",
	}
	// Methods that send the same body builders as a covered row (streams and edits share them).
	sameBodyAs := map[string]string{
		"ChatCompletionStream": "ChatCompletion", "ResponsesStream": "Responses", "ImageGenerationStream": "ImageGeneration",
		"CachedContentUpdate": "CachedContentCreate", "TextCompletion": "ChatCompletion",
		"TextCompletionStream": "ChatCompletion", "ImageEdit": "ImageGeneration", "ImageEditStream": "ImageGeneration",
		"VideoEdit": "VideoGeneration", "VideoRemix": "VideoGeneration",
	}
	// The raw /vertex passthrough forwards the caller's body as written and is not checked, as the
	// provider docs state (TestVertexPassthroughIsNotCheckedForARestrictedCaller).
	unchecked := []string{"Passthrough", "PassthroughStream"}
	// Methods that never take a caller-named location: they address a provider-issued ID or name, or
	// carry no storage field at all.
	noLocation := []string{
		"BatchCancel", "BatchDelete", "BatchList", "BatchRetrieve", "CachedContentDelete", "CachedContentList", "CachedContentRetrieve",
		"Compaction", "ContainerCreate", "ContainerDelete", "ContainerFileContent", "ContainerFileCreate", "ContainerFileDelete",
		"ContainerFileList", "ContainerFileRetrieve", "ContainerList", "ContainerRetrieve", "ContinuationKeys", "Decision",
		"ExchangeRealtimeWebRTCSDP", "ExtractRealtimeInterimUsage", "ExtractRealtimeTurnOutput", "ExtractRealtimeTurnUsage",
		"GetProviderKey", "ImageVariation", "ListModels", "ModelRetrieve", "NativeRealtimeSetup", "NewRealtimeTranslator", "OCR",
		"RealtimeHeaders", "RealtimeTurnFinalEvent", "RealtimeWebRTCDataChannelLabel", "RealtimeWebSocketSubprotocol",
		"RealtimeWebSocketURL", "Rerank", "ResponsesCancel", "ResponsesDelete", "ResponsesInputItems", "ResponsesRetrieve",
		"ResponsesRetrieveStream", "ShouldAccumulateRealtimeOutput", "ShouldForwardRealtimeEvent", "ShouldStartRealtimeTurn",
		"Speech", "SpeechStream", "SupportsRealtimeAPI", "SupportsRealtimeWebRTC", "ToBifrostRealtimeEvent", "ToProviderRealtimeEvent",
		"CallerStorageKeys", // key selection for the rows above, not an operation
		"Transcription", "TranscriptionStream", "VideoDelete", "VideoDownload", "VideoList", "VideoRetrieve",
	}
	rows := map[string]bool{}
	for _, op := range vertexStorageOps() {
		rows[op.name] = true
	}
	known := map[string]bool{}
	for method, row := range covered {
		known[method] = true
		if !rows[row] {
			t.Errorf("%s is listed as covered by row %q, which vertexStorageOps does not have", method, row)
		}
	}
	for method, base := range sameBodyAs {
		known[method] = true
		if _, ok := covered[base]; !ok {
			t.Errorf("%s shares its body with %s, which has no row", method, base)
		}
	}
	for _, method := range append(unchecked, noLocation...) {
		known[method] = true
	}
	providerType := reflect.TypeOf(&VertexProvider{})
	for i := 0; i < providerType.NumMethod(); i++ {
		if name := providerType.Method(i).Name; !known[name] {
			t.Errorf("VertexProvider.%s is not classified: add a vertexStorageOps row if it can name a Cloud Storage location, or list it as one that cannot", name)
		}
	}
}

// vertexSelectionKeys returns a pool of three keys that allow a restricted caller different
// locations: no list and no opt-out (allows none), a list of team-files/uploads/, and the opt-out.
func vertexSelectionKeys(t testing.TB) []schemas.Key {
	t.Helper()
	build := func(id, batch string) schemas.Key {
		key := schemas.Key{ID: id, VertexKeyConfig: &schemas.VertexKeyConfig{ProjectID: *schemas.NewSecretVar("project-123"), Region: *schemas.NewSecretVar("us-west1")}}
		if batch != "" {
			var cfg schemas.BatchGCSConfig
			if err := json.Unmarshal([]byte(batch), &cfg); err != nil {
				t.Fatal(err)
			}
			key.VertexKeyConfig.BatchGCSConfig = &cfg
		}
		return key
	}
	return []schemas.Key{
		build("open", ""),
		build("listed", `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`),
		build("opt-out", `{"allow_any_bucket":true}`),
	}
}

// vertexSelectionProvider returns a provider built the way Bifrost builds one, for key selection.
func vertexSelectionProvider(t testing.TB) *VertexProvider {
	t.Helper()
	config := &schemas.ProviderConfig{}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, vertexEndpointTestLogger{})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

// keyIDs returns the IDs of keys, in order.
func keyIDs(keys []schemas.Key) []string {
	ids := make([]string, 0, len(keys))
	for _, key := range keys {
		ids = append(ids, key.ID)
	}
	return ids
}

// Key selection keeps, for a restricted caller, only the keys that allow every Cloud Storage location
// the body sent with each key names (built per key alias, as sending builds it), a file upload's
// target, or a batch job's locations and records. A request that names no location, a pool whose keys
// agree, a passthrough and a large-payload body (both sent unchecked) keep every key.
func TestVertexCallerStorageKeys(t *testing.T) {
	provider := vertexSelectionProvider(t)
	chat := func(model, fileURL string) *schemas.BifrostRequest {
		text := "hi"
		blocks := []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeText, Text: &text}}
		if fileURL != "" {
			blocks = append(blocks, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{FileURL: &fileURL}})
		}
		return &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: model,
			Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: blocks}}}}}
	}
	passthrough := func(uri string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{Method: http.MethodPost,
			Body: []byte(`{"contents":[{"parts":[{"fileData":{"fileUri":"` + uri + `"}}]}]}`)}}
	}
	upload := func(bucket, prefix string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.FileUploadRequest, FileUploadRequest: &schemas.BifrostFileUploadRequest{Provider: schemas.Vertex, Filename: "a.jsonl",
			StorageConfig: &schemas.FileStorageConfig{GCS: &schemas.GCSStorageConfig{Bucket: bucket, Prefix: prefix}}}}
	}
	withExtra := func(req *schemas.BifrostRequest, extra map[string]any) *schemas.BifrostRequest {
		req.ChatRequest.Params = &schemas.ChatParameters{ExtraParams: extra}
		return req
	}
	batch := func(output, input string, recordURI string) *schemas.BifrostRequest {
		model := "gemini-2.5-flash"
		b := &schemas.BifrostBatchCreateRequest{Provider: schemas.Vertex, Model: &model, InputFileID: input, OutputFolder: &schemas.BatchOutputFolder{URL: output}}
		if recordURI != "" {
			b.Requests = []schemas.BatchRequestItem{{CustomID: "r", Body: map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"fileData": map[string]any{"mimeType": "application/pdf", "fileUri": recordURI}}}}}}}}
		}
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: b}
	}
	responses := func(messages ...schemas.ResponsesMessage) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash", Input: messages}}
	}
	responsesFile := func(fileURL string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeFile, ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: new(fileURL)}}}}}
	}
	chatArgs := func(arguments string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash",
			Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{
				{ID: new("c1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: new("read"), Arguments: arguments}}}}}}}}
	}
	userText := func(text string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash",
			Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new(text)}}}}}
	}
	embedding := func(uri string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.EmbeddingRequest, EmbeddingRequest: &schemas.BifrostEmbeddingRequest{Provider: schemas.Vertex, Model: "multimodalembedding@001",
			Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: new(uri)}}}}}}}
	}
	countTokens := func(model, fileURL string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.CountTokensRequest, CountTokensRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: model,
			Input: []schemas.ResponsesMessage{responsesFile(fileURL)}}}
	}
	batchExtra := func(req *schemas.BifrostRequest, extra map[string]any) *schemas.BifrostRequest {
		req.BatchCreateRequest.ExtraParams = extra
		return req
	}
	rawBatch := func(body string) *schemas.BifrostRequest {
		model := "gemini-2.5-flash"
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: schemas.Vertex, Model: &model,
			InputFileID: "gs://other-bucket/typed-in.jsonl", OutputFolder: &schemas.BatchOutputFolder{URL: "gs://other-bucket/typed-out/"}, RawRequestBody: []byte(body)}}
	}
	outputElsewhere := map[string]any{"outputConfig": map[string]any{"gcsDestination": map[string]any{"outputUriPrefix": "gs://other-bucket/out/"}}}
	outputInside := map[string]any{"outputConfig": map[string]any{"gcsDestination": map[string]any{"outputUriPrefix": "gs://team-files/uploads/out/"}}}
	inputReplaced := map[string]any{"inputConfig": map[string]any{"gcsSource": map[string]any{"uris": []any{"gs://team-files/uploads/replacement.jsonl"}}}}
	outside := map[string]any{"custom_source": map[string]any{"uri": "gs://other-bucket/a.pdf"}}
	deep := strings.Repeat(`{"a":`, 200) + `"gs://team-files/uploads/a.pdf"` + strings.Repeat("}", 200)
	all := []string{"open", "listed", "opt-out"}
	for name, tc := range map[string]struct {
		req   *schemas.BifrostRequest
		raw   bool
		extra bool // extra_params are merged into the sent body
		large bool // large-payload mode: the body is streamed unread
		want  []string
	}{
		"typed gemini chat inside the list":           {req: chat("gemini-2.5-flash", "gs://team-files/uploads/report.pdf"), want: []string{"listed", "opt-out"}},
		"typed gemini chat outside the list":          {req: chat("gemini-2.5-flash", "gs://other-bucket/uploads/report.pdf"), want: []string{"opt-out"}},
		"typed claude chat outside the list":          {req: chat("claude-sonnet-4-5", "gs://other-bucket/uploads/report.pdf"), want: []string{"opt-out"}},
		"typed claude chat inside the list":           {req: chat("claude-sonnet-4-5", "gs://team-files/uploads/report.pdf"), want: []string{"listed", "opt-out"}},
		"typed chat naming no location":               {req: chat("gemini-2.5-flash", ""), want: all},
		"tool call arguments are data":                {req: chatArgs(`{"uri":"gs://other-bucket/a.pdf"}`), want: all},
		"tool call arguments nested above the limit":  {req: chatArgs(deep), want: []string{"opt-out"}},
		"a location inside prose is not one":          {req: userText("see gs://other-bucket/a.pdf"), want: all},
		"a JSON document quoted in user text":         {req: userText(`{"uri":"gs://other-bucket/a.pdf"}`), want: all},
		"extra_params merged into the body":           {req: withExtra(chat("gemini-2.5-flash", ""), outside), extra: true, want: []string{"opt-out"}},
		"extra_params that are not sent":              {req: withExtra(chat("gemini-2.5-flash", ""), outside), want: all},
		"responses inside the list":                   {req: responses(responsesFile("gs://team-files/uploads/report.pdf")), want: []string{"listed", "opt-out"}},
		"responses outside the list":                  {req: responses(responsesFile("gs://other-bucket/report.pdf")), want: []string{"opt-out"}},
		"embedding outside the list":                  {req: embedding("gs://other-bucket/x.png"), want: []string{"opt-out"}},
		"embedding inside the list":                   {req: embedding("gs://team-files/uploads/x.png"), want: []string{"listed", "opt-out"}},
		"batch output equal to the listed prefix":     {req: batch("gs://team-files/uploads", "gs://team-files/uploads/in.jsonl", ""), want: []string{"listed", "opt-out"}},
		"batch output outside the list":               {req: batch("gs://other-bucket/out/", "gs://team-files/uploads/in.jsonl", ""), want: []string{"opt-out"}},
		"batch with an input file ignores records":    {req: batch("gs://team-files/uploads/out/", "gs://team-files/uploads/in.jsonl", "gs://other-bucket/a.pdf"), want: []string{"listed", "opt-out"}},
		"inline batch records outside the list":       {req: batch("gs://team-files/uploads/out/", "", "gs://other-bucket/a.pdf"), want: []string{"opt-out"}},
		"count tokens outside the list":               {req: countTokens("gemini-2.5-flash", "gs://other-bucket/report.pdf"), want: []string{"opt-out"}},
		"count tokens inside the list":                {req: countTokens("gemini-2.5-flash", "gs://team-files/uploads/report.pdf"), want: []string{"listed", "opt-out"}},
		"claude count tokens outside the list":        {req: countTokens("claude-sonnet-4-5", "gs://other-bucket/report.pdf"), want: []string{"opt-out"}},
		"batch output replaced by extra_params":       {req: batchExtra(batch("gs://team-files/uploads/out/", "gs://team-files/uploads/in.jsonl", ""), outputElsewhere), extra: true, want: []string{"opt-out"}},
		"batch output moved into the list":            {req: batchExtra(batch("gs://other-bucket/out/", "gs://team-files/uploads/in.jsonl", ""), outputInside), extra: true, want: []string{"listed", "opt-out"}},
		"batch extra_params that are not sent":        {req: batchExtra(batch("gs://team-files/uploads/out/", "gs://team-files/uploads/in.jsonl", ""), outputElsewhere), want: []string{"listed", "opt-out"}},
		"inline batch input replaced by extra_params": {req: batchExtra(batch("gs://team-files/uploads/out/", "", "gs://other-bucket/a.pdf"), inputReplaced), extra: true, want: []string{"listed", "opt-out"}},
		"raw batch body inside the list": {req: rawBatch(`{"displayName":"j","model":"publishers/google/models/gemini-2.5-flash","inputConfig":{"instancesFormat":"jsonl","gcsSource":{"uris":["gs://team-files/uploads/in.jsonl"]}},"outputConfig":{"predictionsFormat":"jsonl","gcsDestination":{"outputUriPrefix":"gs://team-files/uploads/out/"}}}`),
			raw: true, want: []string{"listed", "opt-out"}},
		"raw batch body outside the list": {req: rawBatch(`{"displayName":"j","model":"publishers/google/models/gemini-2.5-flash","inputConfig":{"instancesFormat":"jsonl","gcsSource":{"uris":["gs://team-files/uploads/in.jsonl"]}},"outputConfig":{"predictionsFormat":"jsonl","gcsDestination":{"outputUriPrefix":"gs://other-bucket/out/"}}}`),
			raw: true, want: []string{"opt-out"}},
		"file upload inside the list":    {req: upload("team-files", "uploads/"), want: []string{"listed", "opt-out"}},
		"file upload outside the prefix": {req: upload("team-files", "archive/"), want: []string{"opt-out"}},
		"raw chat body outside the list": {req: &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Model: "gemini-2.5-flash",
			RawRequestBody: []byte(`{"contents":[{"parts":[{"fileData":{"fileUri":"gs:\/\/other-bucket\/a"}}]}]}`)}}, raw: true, want: []string{"opt-out"}},
		"escaped scheme in a raw body's fileUri": {req: &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Model: "gemini-2.5-flash",
			RawRequestBody: []byte(`{"contents":[{"parts":[{"fileData":{"fileUri":"\u0067s://other-bucket/a"}}]}]}`)}}, raw: true, want: []string{"opt-out"}},
		"raw chat body is read, not the struct": {req: &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Model: "gemini-2.5-flash",
			RawRequestBody: []byte(`{"contents":[]}`), Input: chat("gemini-2.5-flash", "gs://other-bucket/a.pdf").ChatRequest.Input}}, raw: true, want: all},
		"passthrough body is sent unchecked":    {req: passthrough("gs://other-bucket/x.pdf"), want: all},
		"large payload body is sent unchecked":  {req: chat("gemini-2.5-flash", ""), large: true, want: all},
		"a request with no body keeps the pool": {req: &schemas.BifrostRequest{RequestType: schemas.FileListRequest, FileListRequest: &schemas.BifrostFileListRequest{}}, want: all},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := restrictedVertexCtx(t)
			if tc.raw {
				ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			}
			if tc.extra {
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
			}
			if tc.large {
				ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
				ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, io.Reader(strings.NewReader(`{}`)))
			}
			got := provider.CallerStorageKeys(ctx, tc.req, vertexSelectionKeys(t))
			if !slices.Equal(keyIDs(got), tc.want) {
				t.Errorf("kept %v, want %v", keyIDs(got), tc.want)
			}
		})
	}
	t.Run("a key whose alias names a model family that drops the location keeps its own body", func(t *testing.T) {
		keys := vertexSelectionKeys(t)
		var aliases schemas.KeyAliases
		if err := json.Unmarshal([]byte(`{"gemini-2.5-flash":{"model_id":"claude-sonnet-4-5"}}`), &aliases); err != nil {
			t.Fatal(err)
		}
		keys[1].Aliases = aliases
		got := provider.CallerStorageKeys(restrictedVertexCtx(t), chat("gemini-2.5-flash", "gs://team-files/uploads/report.pdf"), keys)
		if !slices.Equal(keyIDs(got), []string{"listed", "opt-out"}) {
			t.Errorf("kept %v, want the listed and opt-out keys", keyIDs(got))
		}
	})
	t.Run("a pool whose keys agree is kept without a read or an allocation", func(t *testing.T) {
		keys := vertexSelectionKeys(t)
		pool := []schemas.Key{keys[1], keys[1]}
		ctx := restrictedVertexCtx(t)
		req := chat("gemini-2.5-flash", "gs://other-bucket/report.pdf")
		if got := provider.CallerStorageKeys(ctx, req, pool); len(got) != 2 {
			t.Fatalf("kept %v, want both keys", keyIDs(got))
		}
		if allocs := testing.AllocsPerRun(100, func() { _ = provider.CallerStorageKeys(ctx, req, pool) }); allocs != 0 {
			t.Errorf("an agreeing pool allocated %v times, want 0", allocs)
		}
	})
}

// BenchmarkVertexCallerStorageKeys measures key selection for a restricted caller: a pool whose keys
// agree, and a mixed pool for a request that names no location, one that names a location, and one
// with a 512 KiB inline image beside a location.
func BenchmarkVertexCallerStorageKeys(b *testing.B) {
	provider := vertexSelectionProvider(b)
	keys := vertexSelectionKeys(b)
	text, fileURL := "hi", "gs://team-files/uploads/report.pdf"
	plain := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}}}}
	named := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeText, Text: &text}, {Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{FileURL: &fileURL}}}}}}}}
	image := "data:image/png;base64," + strings.Repeat("QUJD", 128<<10)
	inlined := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "gemini-2.5-flash",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: image}},
			{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{FileURL: &fileURL}}}}}}}}
	model := "gemini-2.5-flash"
	batch := &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: schemas.Vertex, Model: &model,
		InputFileID: "gs://team-files/uploads/in.jsonl", OutputFolder: &schemas.BatchOutputFolder{URL: "gs://team-files/uploads/out/"}}}
	countTokens := &schemas.BifrostRequest{RequestType: schemas.CountTokensRequest, CountTokensRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: model,
		Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeFile, ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &fileURL}}}}}}}}
	for _, bc := range []struct {
		name string
		req  *schemas.BifrostRequest
		pool []schemas.Key
	}{
		{"agreeing pool", named, []schemas.Key{keys[1], keys[1]}},
		{"mixed pool, batch with an input file", batch, keys},
		{"mixed pool, count tokens names a location", countTokens, keys},
		{"mixed pool, names no location", plain, keys},
		{"mixed pool, names a location", named, keys},
		{"mixed pool, 512 KiB inline image and a location", inlined, keys},
	} {
		b.Run(bc.name, func(b *testing.B) {
			ctx := restrictedVertexCtx(b)
			b.ReportAllocs()
			for b.Loop() {
				_ = provider.CallerStorageKeys(ctx, bc.req, bc.pool)
			}
		})
	}
}

// BenchmarkVertexCallerLocationCheck measures the per-request location check on a sent body and on a
// file operation's location: a caller without a virtual key, and a virtual-key caller on a key with
// no list and on a key with a list.
func BenchmarkVertexCallerLocationCheck(b *testing.B) {
	keys := vertexSelectionKeys(b)
	plain := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"},{"fileData":{"mimeType":"application/pdf","fileUri":"gs://team-files/uploads/report.pdf"}}]}]}`)
	noLocation := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	for _, bc := range []struct {
		name       string
		restricted bool
		key        schemas.Key
	}{
		{"no virtual key, key with no list", false, keys[0]},
		{"virtual key, key with no list", true, keys[0]},
		{"virtual key, key with a list", true, keys[1]},
	} {
		ctx := plain
		if bc.restricted {
			ctx = restrictedVertexCtx(b)
		}
		b.Run(bc.name+"/sent body", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = callerBodyGCSRefusal(ctx, bc.key, body)
			}
		})
		b.Run(bc.name+"/sent body naming no location", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = callerBodyGCSRefusal(ctx, bc.key, noLocation)
			}
		})
		b.Run(bc.name+"/file location", func(b *testing.B) {
			pool := []schemas.Key{bc.key}
			b.ReportAllocs()
			for b.Loop() {
				_, _ = callerKeysAllowingGCSURI(ctx, pool, "gs://team-files/uploads/a.jsonl")
			}
		})
	}
}
