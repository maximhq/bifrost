package mistral_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/mistral"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func TestMistral(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("MISTRAL_API_KEY")) == "" {
		t.Skip("Skipping Mistral tests because MISTRAL_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:  schemas.Mistral,
		ChatModel: "ministral-8b-latest",
		Fallbacks: []schemas.Fallback{
			{Provider: schemas.Mistral, Model: "ministral-3b-latest"},
		},
		VisionModel:         "pixtral-12b-latest",
		EmbeddingModel:      "codestral-embed",
		TranscriptionModel:  "voxtral-mini-latest", // Mistral's audio transcription model
		ExternalTTSProvider: schemas.OpenAI,
		ExternalTTSModel:    "gpt-4o-mini-tts",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false, // Not supported
			SimpleChat:            true,
			CompletionStream:      true,
			MultiTurnConversation: true,
			ToolCalls:             true,
			ToolCallsStreaming:    true,
			MultipleToolCalls:     true,
			End2EndToolCalling:    true,
			AutomaticFunctionCall: true,
			ImageURL:              true,
			ImageBase64:           true,
			MultipleImages:        true,
			FileBase64:            false, // supports documents url
			FileURL:               false, // bifrost limitation: native mistral api converter needed
			CompleteEnd2End:       true,
			Embedding:             true,
			Transcription:         true,
			TranscriptionStream:   true,
			ListModels:            true,
			Reasoning:             false, // Not supported right now because we are not using native mistral converters
		},
	}

	t.Run("MistralTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

// These SSE fixtures are synthesized from the official Mistral SDK's
// DeltaMessageContent/ThinkChunk contract, not captured incident responses.
// Mistral thinking contains nested text chunks, unlike Anthropic thinking:string.
// All requests terminate at an httptest server and use an explicit dummy key.
func TestMistralContentArray(t *testing.T) {
	cases := []struct {
		name          string
		deltas        []string
		wantText      string
		wantReasoning string
		wantError     bool
		rawDisabled   bool
		customAlias   bool
		chatOnly      bool
		choices       string
		wantToolCall  bool
	}{
		{
			name:          "ThinkingOnly",
			deltas:        []string{`{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"Compute "},{"type":"text","text":"17 times 23."}]}]}`},
			wantReasoning: "Compute 17 times 23.",
		},
		{
			name:     "TextArray",
			deltas:   []string{`{"role":"assistant","content":[{"type":"text","text":"The answer "},{"type":"text","text":"is 391."}]}`},
			wantText: "The answer is 391.",
		},
		{
			name:     "TextArrayAcrossFrames",
			deltas:   []string{`{"role":"assistant","content":[{"type":"text","text":"The answer "}]}`, `{"content":[{"type":"text","text":"is 391."}]}`},
			wantText: "The answer is 391.",
		},
		{
			name: "ThinkingThenText",
			deltas: []string{
				`{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"Compute "},{"type":"text","text":"17 times 23."}]}]}`,
				`{"content":[{"type":"text","text":"The answer "},{"type":"text","text":"is 391."}]}`,
			},
			wantText:      "The answer is 391.",
			wantReasoning: "Compute 17 times 23.",
		},
		{
			name:          "MixedThinkingBeforeText",
			deltas:        []string{`{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"Compute 17 times 23."}]},{"type":"text","text":"391"}]}`},
			wantText:      "391",
			wantReasoning: "Compute 17 times 23.",
		},
		{
			// JSON allows whitespace on both sides of the colon, so a raw byte
			// search for one spelling must not decide whether this frame is
			// normalized.
			name:          "WhitespaceAroundContentArray",
			deltas:        []string{`{"role":"assistant","content": [ {"type":"thinking","thinking":[{"type":"text","text":"Compute."}]} , {"type":"text","text":"391"} ]}`},
			wantText:      "391",
			wantReasoning: "Compute.",
		},
		{
			// One frame can carry a string choice beside an array choice. The
			// string choice has nothing to flatten and must not be rejected as a
			// non-object block.
			name:     "StringChoiceBesideArrayChoice",
			choices:  `[{"index":0,"delta":{"content":[{"type":"text","text":"first"}]},"finish_reason":null},{"index":1,"delta":{"content":"second"},"finish_reason":null}]`,
			wantText: "firstsecond",
			chatOnly: true,
		},
		{
			// A provider may spell a member name with JSON unicode escapes. The
			// escaped key decodes to content, so the frame still carries an array
			// that has to be flattened.
			name:          "EscapedContentKey",
			deltas:        []string{`{"role":"assistant","cont\u0065nt":[{"type":"thinking","thinking":[{"type":"text","text":"Compute 17 times 23."}]},{"type":"text","text":"391"}]}`},
			wantText:      "391",
			wantReasoning: "Compute 17 times 23.",
		},
		{
			// zai-glm-5-3 shape: empty string deltas around closed thinking bursts, first answer text shares the last thinking frame.
			name: "ClosedThinkingWithEmptyDeltas",
			deltas: []string{
				`{"role":"assistant","content":""}`,
				`{"role":"assistant","index":0,"content":""}`,
				`{"index":0,"content":[{"type":"thinking","thinking":[{"type":"text","text":"The user"}],"closed":true}]}`,
				`{"index":0,"content":""}`,
				`{"index":0,"content":[{"type":"thinking","thinking":[{"type":"text","text":" wants hello."}],"closed":true},{"type":"text","text":"hello"}]}`,
				`{"index":0,"content":" there"}`,
			},
			wantText:      "hello there",
			wantReasoning: "The user wants hello.",
		},
		{
			name:      "MixedTextBeforeThinking",
			deltas:    []string{`{"role":"assistant","content":[{"type":"text","text":"must not leak"},{"type":"thinking","thinking":[{"type":"text","text":"Compute."}]}]}`},
			wantError: true,
		},
		{
			name:      "InvalidSecondChoice",
			choices:   `[{"index":0,"delta":{"content":[{"type":"text","text":"must not leak"}]},"finish_reason":null},{"index":1,"delta":{"content":[{"type":"future_chunk","payload":"not text"}]},"finish_reason":null}]`,
			wantError: true,
		},
		{
			name:     "StringControl",
			deltas:   []string{`{"role":"assistant","content":"The answer is 391."}`},
			wantText: "The answer is 391.",
		},
		{
			name:     "NullControl",
			deltas:   []string{`{"role":"assistant","content":null}`, `{"content":"The answer is 391."}`},
			wantText: "The answer is 391.",
		},
		{
			name:     "OmittedControl",
			deltas:   []string{`{"role":"assistant"}`, `{"content":"The answer is 391."}`},
			wantText: "The answer is 391.",
		},
		{
			name:     "EmptyArrayControl",
			deltas:   []string{`{"role":"assistant","content":[]}`, `{"content":"The answer is 391."}`},
			wantText: "The answer is 391.",
		},
		{
			name:        "TextArrayRawDisabled",
			deltas:      []string{`{"role":"assistant","content":[{"type":"text","text":"391"}]}`},
			wantText:    "391",
			rawDisabled: true,
		},
		{
			name:        "TextArrayCustomAlias",
			deltas:      []string{`{"role":"assistant","content":[{"type":"text","text":"391"}]}`},
			wantText:    "391",
			customAlias: true,
		},
		{
			name:          "ThinkingRawDisabled",
			deltas:        []string{`{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"Compute."}]}]}`},
			wantReasoning: "Compute.",
			rawDisabled:   true,
		},
		{
			name:      "MalformedThinkingBlock",
			deltas:    []string{`{"content":[{"type":"thinking","thinking":"Compute."}]}`},
			wantError: true,
		},
		{
			name:      "NontextThinkingChunk",
			deltas:    []string{`{"content":[{"type":"thinking","thinking":[{"type":"image_url","image_url":"https://example.invalid/image.png"}]}]}`},
			wantError: true,
		},
		{
			name:      "NontextArray",
			deltas:    []string{`{"content":[{"type":"image_url","image_url":"https://example.invalid/image.png"}]}`},
			wantError: true,
		},
		{
			name:      "UnknownArrayBlock",
			deltas:    []string{`{"content":[{"type":"future_chunk","payload":"not text"}]}`},
			wantError: true,
		},
		{
			name:      "MalformedTextBlock",
			deltas:    []string{`{"content":[{"type":"text"}]}`},
			wantError: true,
		},
		{
			name:      "NumericContent",
			deltas:    []string{`{"content":42}`},
			wantError: true,
		},
		{
			name:      "MalformedJSON",
			deltas:    []string{`{"content":`},
			wantError: true,
		},
		{
			name:         "MultipleChoicesAndToolCalls",
			choices:      `[{"index":0,"delta":{"role":"assistant","content":[{"type":"text","text":"first"}],"tool_calls":[{"index":0,"id":"call-local","type":"function","function":{"name":"local_tool","arguments":"{}"}}]},"finish_reason":null},{"index":1,"delta":{"content":[{"type":"text","text":"second"}]},"finish_reason":null}]`,
			wantText:     "firstsecond",
			wantToolCall: true,
			chatOnly:     true, // The existing chat-to-Responses fallback maps only choice zero.
		},
	}
	for _, api := range []string{"ChatCompletionStream", "ResponsesStream"} {
		t.Run(api, func(t *testing.T) {
			for _, tc := range cases {
				if tc.chatOnly && api != "ChatCompletionStream" {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					frames := make([]string, 0, len(tc.deltas)+1)
					for _, delta := range tc.deltas {
						frames = append(frames, mistralContentArrayFrame(`[{"index":0,"delta":`+delta+`,"finish_reason":null}]`))
					}
					if tc.choices != "" {
						frames = append(frames, mistralContentArrayFrame(tc.choices))
					}
					frames = append(frames, mistralContentArrayFinishFrame)
					server := mistralContentArrayServer(t, frames)
					defer server.Close()
					config := &schemas.ProviderConfig{
						NetworkConfig:       schemas.NetworkConfig{BaseURL: server.URL, AllowPrivateNetwork: true},
						SendBackRawResponse: !tc.rawDisabled,
					}
					providerName := schemas.Mistral
					if tc.customAlias {
						providerName = schemas.ModelProvider("offline-mistral-alias")
						config.CustomProviderConfig = &schemas.CustomProviderConfig{CustomProviderKey: string(providerName), BaseProviderType: schemas.Mistral}
					}
					provider := mistral.NewMistralProvider(config, mistralContentArrayLogger{t})
					if provider.GetProviderKey() != providerName {
						t.Fatalf("provider alias changed: got %q, want %q", provider.GetProviderKey(), providerName)
					}
					parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
					key := schemas.Key{Value: *schemas.NewSecretVar("offline-mistral-content-array-key")}
					var hookCalls, terminalHookCalls, errorHookCalls, finalizerCalls atomic.Int32
					finalized := make(chan struct{})
					finalizer := func(context.Context) {
						if finalizerCalls.Add(1) == 1 {
							close(finalized)
						}
					}
					postHook := func(ctx *schemas.BifrostContext, response *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
						hookCalls.Add(1)
						if err != nil {
							errorHookCalls.Add(1)
						}
						if final, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool); final {
							terminalHookCalls.Add(1)
						}
						return response, err
					}
					chatRequest := &schemas.BifrostChatRequest{
						Provider: providerName,
						Model:    "magistral-small-latest",
						Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What is 17 times 23?")}}},
					}
					var stream chan *schemas.BifrostStreamChunk
					var startupError *schemas.BifrostError
					if api == "ChatCompletionStream" {
						stream, startupError = provider.ChatCompletionStream(ctx, postHook, finalizer, key, chatRequest)
					} else {
						stream, startupError = provider.ResponsesStream(ctx, postHook, finalizer, key, chatRequest.ToResponsesRequest())
					}
					if startupError != nil || stream == nil {
						t.Fatalf("local stream did not start: %+v", startupError)
					}
					chunks := mistralContentArrayDrain(t, stream)
					if len(chunks) == 0 {
						t.Fatal("stream closed without chunks")
					}
					select {
					case <-finalized:
					case <-time.After(time.Second):
						t.Fatal("stream finalizer not called")
					}
					wantErrors := int32(0)
					if tc.wantError {
						wantErrors = 1
					}
					if int(hookCalls.Load()) != len(chunks) || errorHookCalls.Load() != wantErrors || terminalHookCalls.Load() != 1 || finalizerCalls.Load() != 1 {
						t.Errorf("post-hook lifecycle: calls=%d chunks=%d errors=%d terminal=%d", hookCalls.Load(), len(chunks), errorHookCalls.Load(), terminalHookCalls.Load())
					}
					var text, reasoning strings.Builder
					finishCount, usageCount, completedCount, errorCount, toolCount := 0, 0, 0, 0, 0
					var rawFrames []string
					choiceIndices := map[int]bool{}
					var anthropicEvents []*anthropic.AnthropicStreamEvent
					conversionContext := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
					for _, chunk := range chunks {
						if chunk.BifrostError != nil {
							errorCount++
							if !tc.wantError || chunk.BifrostError.Error == nil || chunk.BifrostError.Error.Message != schemas.ErrProviderResponseUnmarshal || chunk.BifrostError.Error.Error == nil {
								t.Errorf("unexpected late stream error: %+v", chunk.BifrostError)
							}
							rawFrames = append(rawFrames, mistralContentArrayRaw(t, chunk.BifrostError.ExtraFields.RawResponse))
							if api == "ResponsesStream" {
								wireError := anthropic.ToAnthropicResponsesStreamError(chunk.BifrostError)
								var convertedError anthropic.AnthropicMessageError
								payload := strings.TrimSpace(strings.TrimPrefix(wireError, "event: error\ndata: "))
								if !strings.HasPrefix(wireError, "event: error\ndata: ") || json.Unmarshal([]byte(payload), &convertedError) != nil || convertedError.Type != "error" || convertedError.Error.Type != "api_error" || convertedError.Error.Message != schemas.ErrProviderResponseUnmarshal {
									t.Errorf("Anthropic stream lost clear provider error: %s", wireError)
								}
							}
						}
						if chat := chunk.BifrostChatResponse; chat != nil {
							rawFrames = append(rawFrames, mistralContentArrayRaw(t, chat.ExtraFields.RawResponse))
							if chat.ID != "mistral-array-stream" || chat.Model != "magistral-small-latest" || chat.Created != 1 {
								t.Errorf("chat envelope changed: id=%q model=%q created=%d", chat.ID, chat.Model, chat.Created)
							}
							for _, choice := range chat.Choices {
								if choice.ChatStreamResponseChoice != nil && choice.Delta != nil {
									for _, call := range choice.Delta.ToolCalls {
										toolCount++
										if call.ID == nil || *call.ID != "call-local" || call.Function.Name == nil || *call.Function.Name != "local_tool" || call.Function.Arguments != "{}" {
											t.Errorf("tool-call metadata changed: %+v", call)
										}
									}
									if choice.Delta.Content != nil {
										text.WriteString(*choice.Delta.Content)
										choiceIndices[choice.Index] = true
									}
									if choice.Delta.Reasoning != nil {
										reasoning.WriteString(*choice.Delta.Reasoning)
									}
								}
								if choice.FinishReason != nil {
									finishCount++
									if *choice.FinishReason != "stop" {
										t.Errorf("finish reason = %q", *choice.FinishReason)
									}
								}
							}
							if chat.Usage != nil {
								usageCount++
								if chat.Usage.PromptTokens != 5 || chat.Usage.CompletionTokens != 8 || chat.Usage.TotalTokens != 13 {
									t.Errorf("chat terminal usage = %+v", chat.Usage)
								}
							}
						}
						if response := chunk.BifrostResponsesStreamResponse; response != nil {
							rawFrames = append(rawFrames, mistralContentArrayRaw(t, response.ExtraFields.RawResponse))
							anthropicEvents = append(anthropicEvents, anthropic.ToAnthropicResponsesStreamResponse(conversionContext, response)...)
							switch response.Type {
							case schemas.ResponsesStreamResponseTypeOutputTextDelta:
								if response.Delta != nil {
									text.WriteString(*response.Delta)
								}
							case schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta:
								if response.Delta != nil {
									reasoning.WriteString(*response.Delta)
								}
							case schemas.ResponsesStreamResponseTypeCompleted:
								completedCount++
								if response.Response == nil || response.Response.Usage == nil {
									t.Error("completed event has no terminal usage")
								} else if u := response.Response.Usage; u.InputTokens != 5 || u.OutputTokens != 8 || u.TotalTokens != 13 {
									t.Errorf("responses terminal usage = %+v", u)
								}
							}
						}
					}
					if text.String() != tc.wantText {
						t.Errorf("answer content lost: got %q, want %q", text.String(), tc.wantText)
					}
					if reasoning.String() != tc.wantReasoning {
						t.Errorf("reasoning content lost: got %q, want %q", reasoning.String(), tc.wantReasoning)
					}
					if tc.wantError {
						if errorCount != 1 || finishCount != 0 || usageCount != 0 || completedCount != 0 || chunks[len(chunks)-1].BifrostError == nil {
							t.Errorf("unsupported content must end with one error and no success: errors=%d finish=%d usage=%d completed=%d", errorCount, finishCount, usageCount, completedCount)
						}
						for _, event := range anthropicEvents {
							if event.Type == anthropic.AnthropicStreamEventTypeMessageDelta || event.Type == anthropic.AnthropicStreamEventTypeMessageStop {
								t.Errorf("Anthropic error stream emitted successful termination: %s", event.Type)
							}
						}
					} else if api == "ChatCompletionStream" {
						if finishCount != 1 || usageCount != 1 {
							t.Errorf("chat terminal lifecycle: finish=%d usage=%d", finishCount, usageCount)
						}
					} else {
						if completedCount != 1 {
							t.Errorf("completed event count = %d, want 1", completedCount)
						}
						mistralContentArrayAnthropicLifecycle(t, anthropicEvents, tc.wantText, tc.wantReasoning)
					}
					if tc.wantToolCall && toolCount != 1 {
						t.Errorf("tool-call count = %d, want 1", toolCount)
					}
					if tc.choices != "" && !tc.wantError && (!choiceIndices[0] || !choiceIndices[1]) {
						t.Errorf("multiple-choice indices lost: %v", choiceIndices)
					}
					joinedRaw := strings.Join(rawFrames, "\n\n")
					if tc.rawDisabled {
						if strings.TrimSpace(joinedRaw) != "" {
							t.Errorf("raw capture disabled but emitted %q", joinedRaw)
						}
					} else {
						wantRaw := frames
						if tc.wantError {
							wantRaw = frames[:1]
						}
						for _, frame := range wantRaw {
							if count := strings.Count(joinedRaw, frame); count != 1 {
								t.Errorf("original raw frame appears %d times, want 1: %s", count, frame)
							}
						}
					}
					t.Logf("drained=%d hooks=%d terminal_hooks=%d answer=%q reasoning=%q finish=%d usage=%d completed=%d", len(chunks), hookCalls.Load(), terminalHookCalls.Load(), text.String(), reasoning.String(), finishCount, usageCount, completedCount)
				})
			}
		})
	}
}

const mistralContentArrayFinishFrame = `{"id":"mistral-array-stream","object":"chat.completion.chunk","created":1,"model":"magistral-small-latest","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":8,"total_tokens":13}}`

func mistralContentArrayFrame(choices string) string {
	return `{"id":"mistral-array-stream","object":"chat.completion.chunk","created":1,"model":"magistral-small-latest","choices":` + choices + `}`
}

func mistralContentArrayRaw(t *testing.T, raw any) string {
	t.Helper()
	switch value := raw.(type) {
	case nil:
		return ""
	case string:
		return value
	case json.RawMessage:
		return string(value)
	case []byte:
		return string(value)
	default:
		t.Errorf("raw response was decoded rather than preserved: %T", raw)
		return ""
	}
}

func mistralContentArrayServer(t *testing.T, frames []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer offline-mistral-content-array-key" {
			t.Errorf("unexpected local request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["stream"] != true || request["model"] != "magistral-small-latest" {
			t.Errorf("expected actual streaming request: body=%+v error=%v", request, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, frame := range frames {
			_, err := fmt.Fprintf(w, "data: %s\n\n", frame)
			if err != nil {
				t.Errorf("write local SSE: %v", err)
				return
			}
			flusher.Flush()
		}
		_, err := fmt.Fprint(w, "data: [DONE]\n\n")
		if err != nil {
			t.Errorf("write local terminal SSE: %v", err)
		}
		flusher.Flush()
	}))
}

func mistralContentArrayDrain(t *testing.T, stream <-chan *schemas.BifrostStreamChunk) []*schemas.BifrostStreamChunk {
	t.Helper()
	var chunks []*schemas.BifrostStreamChunk
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case chunk, open := <-stream:
			if !open {
				return chunks
			}
			if chunk == nil {
				t.Error("nil stream chunk")
				continue
			}
			chunks = append(chunks, chunk)
		case <-timer.C:
			t.Fatal("local stream did not close; this is not a content-array assertion reproduction")
		}
	}
}

func mistralContentArrayAnthropicLifecycle(t *testing.T, events []*anthropic.AnthropicStreamEvent, wantText, wantReasoning string) {
	t.Helper()
	open := map[int]anthropic.AnthropicContentBlockType{}
	starts, stops := map[int]int{}, map[int]int{}
	var blockTypes []anthropic.AnthropicContentBlockType
	var text, reasoning strings.Builder
	messageStarts, messageDeltas, messageStops := 0, 0, 0
	for _, event := range events {
		switch event.Type {
		case anthropic.AnthropicStreamEventTypeMessageStart:
			messageStarts++
		case anthropic.AnthropicStreamEventTypeMessageDelta:
			messageDeltas++
			if event.Usage == nil || event.Usage.InputTokens != 5 || event.Usage.OutputTokens != 8 || event.Delta == nil || event.Delta.StopReason == nil || *event.Delta.StopReason != anthropic.AnthropicStopReasonEndTurn {
				t.Errorf("Anthropic terminal usage/stop reason changed: usage=%+v delta=%+v", event.Usage, event.Delta)
			}
		case anthropic.AnthropicStreamEventTypeMessageStop:
			messageStops++
		case anthropic.AnthropicStreamEventTypeContentBlockStart:
			if event.Index == nil || event.ContentBlock == nil {
				t.Error("Anthropic block start lacks index/type")
				continue
			}
			index := *event.Index
			starts[index]++
			if starts[index] != 1 {
				t.Errorf("Anthropic block %d started more than once", index)
			}
			open[index] = event.ContentBlock.Type
			blockTypes = append(blockTypes, event.ContentBlock.Type)
		case anthropic.AnthropicStreamEventTypeContentBlockDelta:
			if event.Index == nil || event.Delta == nil {
				t.Error("Anthropic delta lacks index/payload")
				continue
			}
			blockType, exists := open[*event.Index]
			if !exists {
				t.Errorf("Anthropic delta targets unopened or closed block %d", *event.Index)
			}
			switch event.Delta.Type {
			case anthropic.AnthropicStreamDeltaTypeText:
				if blockType != anthropic.AnthropicContentBlockTypeText {
					t.Errorf("text delta targets %q", blockType)
				}
				if event.Delta.Text != nil {
					text.WriteString(*event.Delta.Text)
				}
			case anthropic.AnthropicStreamDeltaTypeThinking:
				if blockType != anthropic.AnthropicContentBlockTypeThinking {
					t.Errorf("thinking delta targets %q", blockType)
				}
				if event.Delta.Thinking != nil {
					reasoning.WriteString(*event.Delta.Thinking)
				}
			default:
				t.Errorf("unexpected Anthropic delta type %q", event.Delta.Type)
			}
		case anthropic.AnthropicStreamEventTypeContentBlockStop:
			if event.Index == nil {
				t.Error("Anthropic block stop lacks index")
				continue
			}
			index := *event.Index
			stops[index]++
			if _, exists := open[index]; !exists || stops[index] != 1 {
				t.Errorf("Anthropic block %d stopped without one open start", index)
			}
			delete(open, index)
		}
	}
	if len(open) != 0 || len(starts) != len(stops) {
		t.Errorf("Anthropic unclosed blocks: open=%v starts=%v stops=%v", open, starts, stops)
	}
	if messageStarts != 1 || messageDeltas != 1 || messageStops != 1 {
		t.Errorf("Anthropic message lifecycle: starts=%d deltas=%d stops=%d", messageStarts, messageDeltas, messageStops)
	}
	if len(events) == 0 || events[len(events)-1].Type != anthropic.AnthropicStreamEventTypeMessageStop {
		t.Error("Anthropic message_stop is not terminal")
	}
	var wantTypes []anthropic.AnthropicContentBlockType
	if wantReasoning != "" {
		wantTypes = append(wantTypes, anthropic.AnthropicContentBlockTypeThinking)
	}
	if wantText != "" {
		wantTypes = append(wantTypes, anthropic.AnthropicContentBlockTypeText)
	}
	if fmt.Sprint(blockTypes) != fmt.Sprint(wantTypes) {
		t.Errorf("Anthropic block order: got %v, want %v", blockTypes, wantTypes)
	}
	if text.String() != wantText {
		t.Errorf("Anthropic answer content lost: got %q, want %q", text.String(), wantText)
	}
	if reasoning.String() != wantReasoning {
		t.Errorf("Anthropic reasoning content lost: got %q, want %q", reasoning.String(), wantReasoning)
	}
	t.Logf("Anthropic converted=%d block_types=%v answer=%q reasoning=%q", len(events), blockTypes, text.String(), reasoning.String())
}

type mistralContentArrayLogger struct{ t *testing.T }

func (l mistralContentArrayLogger) Debug(string, ...any) {}
func (l mistralContentArrayLogger) Info(string, ...any)  {}
func (l mistralContentArrayLogger) Warn(message string, args ...any) {
	l.t.Logf("provider warning: "+message, args...)
}
func (l mistralContentArrayLogger) Error(message string, args ...any) {
	l.t.Logf("provider error: "+message, args...)
}
func (l mistralContentArrayLogger) Fatal(message string, args ...any) {
	l.t.Errorf("provider fatal: "+message, args...)
}
func (l mistralContentArrayLogger) SetLevel(schemas.LogLevel)              {}
func (l mistralContentArrayLogger) SetOutputType(schemas.LoggerOutputType) {}
func (l mistralContentArrayLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// mistralChatCompletionAgainstBody runs one ChatCompletion against a local server
// that answers with the given body, which is all the content array tests need.
func mistralChatCompletionAgainstBody(t *testing.T, responseBody string) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected local request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()

	provider := mistral.NewMistralProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 30},
	}, bifrost.NewNoOpLogger())

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	return provider.ChatCompletion(ctx, schemas.Key{Value: *schemas.NewSecretVar("offline-mistral-key")}, &schemas.BifrostChatRequest{
		Provider: schemas.Mistral,
		Model:    "magistral-small-latest",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What is 17 times 23?")}}},
	})
}

// A non-streaming reasoning answer arrives as content chunks with the thinking
// before the text. The thinking belongs in the message reasoning and the answer
// in its content, not in an empty thinking content block.
func TestMistralChatCompletionContentArray(t *testing.T) {
	t.Parallel()

	const responseBody = `{"id":"mistral-content-array","object":"chat.completion","created":1,"model":"magistral-small-latest","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"Compute 17 times 23."}]},{"type":"text","text":"391"}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":8,"total_tokens":13}}`

	response, bifrostErr := mistralChatCompletionAgainstBody(t, responseBody)
	require.Nil(t, bifrostErr)
	require.Len(t, response.Choices, 1)

	message := response.Choices[0].Message
	require.NotNil(t, message)
	require.NotNil(t, message.Content)
	require.NotNil(t, message.Content.ContentStr)
	require.Equal(t, "391", *message.Content.ContentStr)
	require.NotNil(t, message.ChatAssistantMessage)
	require.NotNil(t, message.Reasoning)
	require.Equal(t, "Compute 17 times 23.", *message.Reasoning)

	responses := response.ToBifrostResponsesResponse()
	require.Len(t, responses.Output, 2)
	require.NotNil(t, responses.Output[0].Type)
	require.Equal(t, schemas.ResponsesMessageTypeReasoning, *responses.Output[0].Type)
	require.NotNil(t, responses.Output[1].Type)
	require.Equal(t, schemas.ResponsesMessageTypeMessage, *responses.Output[1].Type)
}

// A non-streaming citation answer interleaves text and reference blocks. Only the
// thinking plus text array is flattened, so a valid reference block must leave the
// body untouched instead of failing the whole call.
func TestMistralChatCompletionCitationContentArray(t *testing.T) {
	t.Parallel()

	const responseBody = `{"id":"mistral-citation-array","object":"chat.completion","created":1,"model":"mistral-small-latest","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"The filings are"},{"type":"reference","reference_ids":[0]},{"type":"text","text":" in the annual report."}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":8,"total_tokens":13}}`

	response, bifrostErr := mistralChatCompletionAgainstBody(t, responseBody)
	require.Nil(t, bifrostErr)
	require.Len(t, response.Choices, 1)

	message := response.Choices[0].Message
	require.NotNil(t, message)
	require.NotNil(t, message.Content)
	require.Nil(t, message.Content.ContentStr)
	require.Len(t, message.Content.ContentBlocks, 3)
	require.Equal(t, schemas.ChatContentBlockType("text"), message.Content.ContentBlocks[0].Type)
	require.NotNil(t, message.Content.ContentBlocks[0].Text)
	require.Equal(t, "The filings are", *message.Content.ContentBlocks[0].Text)
	require.Equal(t, schemas.ChatContentBlockType("reference"), message.Content.ContentBlocks[1].Type)
	require.Len(t, message.Content.ContentBlocks[1].ReferenceIDs, 1)
	require.Equal(t, "0", message.Content.ContentBlocks[1].ReferenceIDs[0].String())
	require.Equal(t, schemas.ChatContentBlockType("text"), message.Content.ContentBlocks[2].Type)
	require.NotNil(t, message.Content.ContentBlocks[2].Text)
	require.Equal(t, " in the annual report.", *message.Content.ContentBlocks[2].Text)

	// The gateway answers the client with the JSON form of this response, so the
	// reference block has to survive that pass too, in place and with its payload,
	// not only the decode.
	wire, err := json.Marshal(response)
	require.NoError(t, err)

	var sent struct {
		Choices []struct {
			Message struct {
				Content []struct {
					Type         string            `json:"type"`
					Text         string            `json:"text"`
					ReferenceIDs []json.RawMessage `json:"reference_ids"`
				} `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	require.NoError(t, json.Unmarshal(wire, &sent))
	require.Len(t, sent.Choices, 1)
	require.Len(t, sent.Choices[0].Message.Content, 3)
	require.Equal(t, "text", sent.Choices[0].Message.Content[0].Type)
	require.Equal(t, "The filings are", sent.Choices[0].Message.Content[0].Text)
	require.Equal(t, "reference", sent.Choices[0].Message.Content[1].Type)
	require.Len(t, sent.Choices[0].Message.Content[1].ReferenceIDs, 1)
	require.Equal(t, "0", string(sent.Choices[0].Message.Content[1].ReferenceIDs[0]))
	require.Equal(t, "text", sent.Choices[0].Message.Content[2].Type)
	require.Equal(t, " in the annual report.", sent.Choices[0].Message.Content[2].Text)
}

// A reference block can carry a string entry next to an integer index. Mistral
// sends both forms in the same array, so a typed []int field fails the whole
// response on the string entry and loses the answer with it.
func TestMistralChatCompletionMixedReferenceIDsContentArray(t *testing.T) {
	t.Parallel()

	const responseBody = `{"id":"mistral-reference-ids","object":"chat.completion","created":1,"model":"mistral-small-latest","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"The filings are"},{"type":"reference","reference_ids":[7,"source"]}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":8,"total_tokens":13}}`

	response, bifrostErr := mistralChatCompletionAgainstBody(t, responseBody)
	require.Nil(t, bifrostErr)
	require.NotNil(t, response)
	require.Len(t, response.Choices, 1)

	message := response.Choices[0].Message
	require.NotNil(t, message)
	require.NotNil(t, message.Content)
	require.Len(t, message.Content.ContentBlocks, 2)
	block := message.Content.ContentBlocks[1]
	require.Equal(t, schemas.ChatContentBlockType("reference"), block.Type)
	require.Len(t, block.ReferenceIDs, 2)
	require.Equal(t, "7", block.ReferenceIDs[0].String())
	require.Equal(t, "source", block.ReferenceIDs[1].String())

	// The client receives the same two tokens, one bare and one quoted.
	wire, err := json.Marshal(message.Content)
	require.NoError(t, err)
	require.Contains(t, string(wire), `"reference_ids":[7,"source"]`)
}

// A non-streaming answer can interleave text and thinking in an order the flattening
// cannot express. The call still succeeds and the blocks keep the type and order they
// arrived in; schemas.ChatContentBlock has no field for a thinking payload, so this
// case asserts the block types only.
func TestMistralChatCompletionTextThenThinkingContentArray(t *testing.T) {
	t.Parallel()

	const responseBody = `{"id":"mistral-text-then-thinking","object":"chat.completion","created":1,"model":"magistral-small-latest","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"The answer is 391."},{"type":"thinking","thinking":[{"type":"text","text":"Cross-check 391."}]}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":8,"total_tokens":13}}`

	response, bifrostErr := mistralChatCompletionAgainstBody(t, responseBody)
	require.Nil(t, bifrostErr)
	require.Len(t, response.Choices, 1)

	message := response.Choices[0].Message
	require.NotNil(t, message)
	require.NotNil(t, message.Content)
	require.Nil(t, message.Content.ContentStr)
	require.Len(t, message.Content.ContentBlocks, 2)
	require.Equal(t, schemas.ChatContentBlockType("text"), message.Content.ContentBlocks[0].Type)
	require.Equal(t, "The answer is 391.", *message.Content.ContentBlocks[0].Text)
	require.Equal(t, schemas.ChatContentBlockType("thinking"), message.Content.ContentBlocks[1].Type)
}

// One unsupported choice must not cost the others their flattening. With n > 1 the
// reference block keeps its raw array and the reasoning choice in the same response
// still lands as a string answer plus reasoning.
func TestMistralChatCompletionMixedChoicesContentArray(t *testing.T) {
	t.Parallel()

	const responseBody = `{"id":"mistral-mixed-choices","object":"chat.completion","created":1,"model":"magistral-small-latest","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"Compute 17 times 23."}]},{"type":"text","text":"391"}]},"finish_reason":"stop"},{"index":1,"message":{"role":"assistant","content":[{"type":"text","text":"The filings are"},{"type":"reference","reference_ids":[0]}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":8,"total_tokens":13}}`

	response, bifrostErr := mistralChatCompletionAgainstBody(t, responseBody)
	require.Nil(t, bifrostErr)
	require.Len(t, response.Choices, 2)

	flattened := response.Choices[0].Message
	require.NotNil(t, flattened)
	require.NotNil(t, flattened.Content)
	require.NotNil(t, flattened.Content.ContentStr)
	require.Equal(t, "391", *flattened.Content.ContentStr)
	require.NotNil(t, flattened.Reasoning)
	require.Equal(t, "Compute 17 times 23.", *flattened.Reasoning)

	untouched := response.Choices[1].Message
	require.NotNil(t, untouched)
	require.NotNil(t, untouched.Content)
	require.Nil(t, untouched.Content.ContentStr)
	require.Len(t, untouched.Content.ContentBlocks, 2)
	require.Equal(t, schemas.ChatContentBlockType("reference"), untouched.Content.ContentBlocks[1].Type)
	require.Len(t, untouched.Content.ContentBlocks[1].ReferenceIDs, 1)
	require.Equal(t, "0", untouched.Content.ContentBlocks[1].ReferenceIDs[0].String())
}

// An HTTP 200 whose body is an HTML error page has to reach the caller as
// ErrProviderResponseHTML, not as a normalization unmarshal failure.
func TestMistralChatCompletionNonJSONBody(t *testing.T) {
	t.Parallel()

	response, bifrostErr := mistralChatCompletionAgainstBody(t, "<html><body>upstream proxy error</body></html>")
	require.Nil(t, response)
	require.NotNil(t, bifrostErr)
	require.NotNil(t, bifrostErr.Error)
	require.Equal(t, schemas.ErrProviderResponseHTML, bifrostErr.Error.Message)
}

// BenchmarkMistralChatCompletionStringContent pins the cost the non-streaming
// handler adds to the common case, a plain string answer that needs no rewrite.
func BenchmarkMistralChatCompletionStringContent(b *testing.B) {
	for _, size := range []int{1 << 10, 64 << 10, 1 << 20, 10 << 20} {
		b.Run(fmt.Sprintf("%dKB", size>>10), func(b *testing.B) {
			responseBody := mistralStringChatResponse(size)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(responseBody)
			}))
			defer server.Close()

			provider := mistral.NewMistralProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 30},
			}, bifrost.NewNoOpLogger())

			request := &schemas.BifrostChatRequest{
				Provider: schemas.Mistral,
				Model:    "mistral-small-latest",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Summarize the report.")}}},
			}
			key := schemas.Key{Value: *schemas.NewSecretVar("offline-mistral-key")}

			b.SetBytes(int64(len(responseBody)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				if _, bifrostErr := provider.ChatCompletion(ctx, key, request); bifrostErr != nil {
					b.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
				}
			}
		})
	}
}

func mistralStringChatResponse(contentSize int) []byte {
	var body strings.Builder
	body.WriteString(`{"id":"mistral-string","object":"chat.completion","created":1,"model":"mistral-small-latest","choices":[{"index":0,"message":{"role":"assistant","content":"`)
	body.WriteString(strings.Repeat("a", contentSize))
	body.WriteString(`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":8,"total_tokens":13}}`)
	return []byte(body.String())
}

// A retrieve must land on /v1/models/{model} with the key's bearer token, map Mistral's
// model card onto the Bifrost shape, surface an upstream 404, and refuse a path-shaping id.
func TestMistralModelRetrieve(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var gotPath, gotMethod, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotMethod, gotAuth = r.URL.Path, r.Method, r.Header.Get("Authorization")
		mu.Unlock()
		if r.URL.Path == "/v1/models/nope" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"object":"error","message":"Invalid model: nope","type":"invalid_model","code":"1500"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"mistral-large-2411","object":"model","created":1731974400,"owned_by":"mistralai","name":"Mistral Large","description":"Top-tier reasoning model","max_context_length":131072,"aliases":["mistral-large-latest"],"capabilities":{"completion_chat":true,"function_calling":true},"type":"base"}`))
	}))
	defer server.Close()

	provider := mistral.NewMistralProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 30},
	}, bifrost.NewNoOpLogger())

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: *schemas.NewSecretVar("mistral-test")}

	// Retrieving an alias returns the concrete model it points at.
	response, bifrostErr := provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "mistral-large-latest"})
	require.Nil(t, bifrostErr)

	mu.Lock()
	path, method, auth := gotPath, gotMethod, gotAuth
	mu.Unlock()
	require.Equal(t, "/v1/models/mistral-large-latest", path)
	require.Equal(t, http.MethodGet, method)
	require.Equal(t, "Bearer mistral-test", auth)

	require.Equal(t, "mistral/mistral-large-2411", response.ID)
	require.Equal(t, schemas.Ptr("Mistral Large"), response.Name)
	require.Equal(t, schemas.Ptr(131072), response.ContextLength)
	require.Equal(t, schemas.Ptr(int64(1731974400)), response.Created)
	require.Equal(t, schemas.Ptr("mistralai"), response.OwnedBy)

	_, bifrostErr = provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "nope"})
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusNotFound), bifrostErr.StatusCode)

	_, bifrostErr = provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "../models"})
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusBadRequest), bifrostErr.StatusCode)
}
