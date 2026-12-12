package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type sessionLoggingStore struct {
	logstore.LogStore
}

func (sessionLoggingStore) ListUserAgentMappings(context.Context, bool) ([]logstore.UserAgentMapping, error) {
	return nil, nil
}

func TestSessionLoggingHeaders(t *testing.T) {
	live := livestoretest.WithClientSettings(t, configstore.ClientConfig{LoggingHeaders: []string{"x-custom-*", "x-exact"}})
	plugin, err := logging.Init(context.Background(), &logging.Config{}, &mockLogger{}, sessionLoggingStore{}, nil, live, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	var entries []*logstore.Log
	plugin.SetLogCallback(func(_ context.Context, entry *logstore.Log) { entries = append(entries, entry) })

	for _, transport := range []string{"responses", "realtime-websocket", "realtime-webrtc", "live-websocket", "live-webrtc"} {
		t.Run(transport, func(t *testing.T) {
			sessions := make([]*schemas.BifrostContext, 0, 3)
			for _, tenant := range []string{"acme", "other", ""} {
				requestCtx := &fasthttp.RequestCtx{}
				if tenant != "" {
					requestCtx.Request.Header.Set("X-Bf-Lh-Tenant", tenant)
					requestCtx.Request.Header.Set("X-Custom-Identity", tenant+"-user")
					requestCtx.Request.Header.Set("X-Exact", tenant+"-exact")
					requestCtx.Request.Header.Set("X-Unselected", "not-logged")
					requestCtx.Request.Header.Set("X-Bf-Lh-Cost-Center", "caller")
					requestCtx.Request.Header.Set("X-Bf-Lh-"+schemas.LoadBalancerMetadataPrefix+"decision", "spoofed")
				}
				setupHeaders := captureSessionHeaders(requestCtx)
				var sessionCtx *schemas.BifrostContext
				var cancel context.CancelFunc
				switch transport {
				case "realtime-webrtc":
					setupCtx, setupCancel := lib.ConvertToBifrostContext(requestCtx, testWSHandlerStore{})
					sessionCtx, cancel = newRealtimeRelayContext(setupCtx)
					setupCancel()
				case "live-websocket", "live-webrtc":
					setupCtx, setupCancel := createBifrostContextFromHeaders(testWSHandlerStore{}, setupHeaders)
					sessionCtx, cancel = (&liveGateway{handlerStore: testWSHandlerStore{}}).sessionContext(setupHeaders, setupCtx, nil, "/v1/live")
					setupCancel()
				default:
					sessionCtx, cancel = createBifrostContextFromHeaders(testWSHandlerStore{}, setupHeaders)
				}
				t.Cleanup(cancel)
				requestCtx.Request.Reset()
				sessionCtx.SetValue(governanceVirtualKeyMetadataContextKey, map[string]string{"cost-center": "governed"})
				sessionCtx.SetValue(schemas.BifrostIsAsyncRequest, true)
				sessions = append(sessions, sessionCtx)
			}

			for turn, kind := range []string{"voice", "backend", "voice"} {
				for index, tenant := range []string{"acme", "other", ""} {
					sessionID := fmt.Sprintf("%s-session-%d", transport, index)
					requestID := fmt.Sprintf("%s-turn-%d", sessionID, turn)
					var ctx *schemas.BifrostContext
					requestType := schemas.RealtimeRequest
					switch transport {
					case "responses":
						ctx = sessions[index]
						ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
						requestType = schemas.WebSocketResponsesRequest
					case "live-websocket", "live-webrtc":
						meter := newLiveMeter(nil, sessions[index], schemas.OpenAI, schemas.Key{}, sessionID)
						ctx = meter.unitContext(requestID, turn > 0, kind)
						ctx.SetValue(schemas.BifrostContextKeyLiveSessionStart, turn == 0)
						requestType = schemas.LiveRequest
					default:
						ctx = newRealtimeTurnContext(sessions[index], requestID, sessionID, "", "", "", nil)
					}
					headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
					require.Equal(t, tenant, headers["x-bf-lh-tenant"])
					if tenant != "" {
						require.Equal(t, tenant+"-user", headers["x-custom-identity"])
						require.Equal(t, tenant+"-exact", headers["x-exact"])
					}
					require.Nil(t, ctx.Value(schemas.BifrostContextKeyExtraHeaders))
					before := len(entries)
					_, _, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
						RequestType:      requestType,
						ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "test-model", Params: &schemas.ResponsesParameters{}},
					})
					require.NoError(t, err)
					if requestType == schemas.LiveRequest && turn > 0 {
						require.Len(t, entries, before)
						continue
					}
					require.Len(t, entries, before+1)
					metadata := entries[before].MetadataParsed
					if tenant == "" {
						require.NotContains(t, metadata, "tenant")
						require.NotContains(t, metadata, "x-custom-identity")
						require.NotContains(t, metadata, "x-exact")
					} else {
						require.Equal(t, tenant, metadata["tenant"])
						require.Equal(t, tenant+"-user", metadata["x-custom-identity"])
						require.Equal(t, tenant+"-exact", metadata["x-exact"])
					}
					require.Equal(t, "governed", metadata["cost-center"])
					require.Equal(t, true, metadata["isAsyncRequest"])
					require.NotContains(t, metadata, "x-unselected")
					require.NotContains(t, metadata, schemas.LoadBalancerMetadataPrefix+"decision")
				}
			}
		})
	}
}

func TestRealtimeTurnFinalEventUsesTranscriptionCompletionOnlyForTranscriptionSessions(t *testing.T) {
	t.Parallel()

	provider := &openai.OpenAIProvider{}
	if got := realtimeTurnFinalEvent(provider, false); got != schemas.RTEventResponseDone {
		t.Fatalf("normal final event = %q, want %q", got, schemas.RTEventResponseDone)
	}
	if got := realtimeTurnFinalEvent(provider, true); got != schemas.RTEventInputAudioTransCompleted {
		t.Fatalf("transcription final event = %q, want %q", got, schemas.RTEventInputAudioTransCompleted)
	}
}

func TestRealtimeTurnCompletionContentModelsTranscriptAsOutputOnlyForTranscriptionSessions(t *testing.T) {
	t.Parallel()

	event := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventInputAudioTransCompleted,
		ExtraParams: map[string]json.RawMessage{
			"item_id":    json.RawMessage(`"item_123"`),
			"transcript": json.RawMessage(`"spoken user turn"`),
		},
	}

	transcriptionSession := bfws.NewSession(nil)
	inputItemID, inputSummary, output := realtimeTurnCompletionContent(transcriptionSession, event, true)
	if inputItemID != "" || inputSummary != "" || output != "spoken user turn" {
		t.Fatalf("transcription completion = (%q, %q, %q), want (empty, empty, transcript)", inputItemID, inputSummary, output)
	}

	normalSession := bfws.NewSession(nil)
	normalSession.AppendRealtimeOutputText("assistant response")
	inputItemID, inputSummary, output = realtimeTurnCompletionContent(normalSession, event, false)
	if inputItemID != "item_123" || inputSummary != "spoken user turn" || output != "assistant response" {
		t.Fatalf("normal completion = (%q, %q, %q), want input transcript and assistant output", inputItemID, inputSummary, output)
	}
}

func TestBuildRealtimeTurnPostResponseModelsTranscriptionAsOutput(t *testing.T) {
	t.Parallel()

	rawResponse := []byte(`{"type":"conversation.item.input_audio_transcription.completed","transcript":"spoken user turn","usage":{"total_tokens":11}}`)
	resp := buildRealtimeTurnPostResponse(&openai.OpenAIProvider{}, schemas.OpenAI, "gpt-4o-transcribe", `{"type":"input_audio_buffer.commit"}`, rawResponse, "spoken user turn", 123, true, nil)
	if resp == nil || resp.ResponsesResponse == nil || len(resp.ResponsesResponse.Output) != 1 {
		t.Fatalf("response = %#v, want one transcription output", resp)
	}
	if resp.ResponsesResponse.ExtraFields.RequestType != schemas.RealtimeRequest {
		t.Fatalf("request type = %q, want realtime", resp.ResponsesResponse.ExtraFields.RequestType)
	}
	if resp.ResponsesResponse.ExtraFields.PricingRequestType != schemas.TranscriptionRequest {
		t.Fatalf("pricing request type = %q, want transcription", resp.ResponsesResponse.ExtraFields.PricingRequestType)
	}
	output := resp.ResponsesResponse.Output[0]
	if output.Content == nil || output.Content.ContentStr == nil || *output.Content.ContentStr != "spoken user turn" {
		t.Fatalf("output content = %#v, want completed transcript", output.Content)
	}
}

func TestBuildRealtimeTurnPreRequestIncludesResponseCreateContent(t *testing.T) {
	t.Parallel()

	event := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventResponseCreate,
		ExtraParams: map[string]json.RawMessage{
			"response": json.RawMessage(`{
				"instructions":"one line on war in english",
				"input":[{"type":"message","role":"user","content":"inline input"}],
				"tools":[{"type":"function","name":"lookup","description":"look something up","parameters":{"type":"object"}}]
			}`),
		},
	}

	req := buildRealtimeTurnPreRequest(schemas.OpenAI, "gpt-realtime", nil, nil, event)
	if req.ResponsesRequest == nil || req.ResponsesRequest.Params == nil {
		t.Fatal("expected response.create parameters in realtime pre-hook request")
	}
	instructions := req.ResponsesRequest.Params.Instructions
	if instructions == nil || *instructions != "one line on war in english" {
		t.Fatalf("unexpected instructions: %#v", instructions)
	}
	if len(req.ResponsesRequest.Input) != 1 {
		t.Fatalf("input length = %d, want 1", len(req.ResponsesRequest.Input))
	}
	if len(req.ResponsesRequest.Params.Tools) != 1 || req.ResponsesRequest.Params.Tools[0].Name == nil || *req.ResponsesRequest.Params.Tools[0].Name != "lookup" {
		t.Fatalf("unexpected tools: %#v", req.ResponsesRequest.Params.Tools)
	}
}

func TestBuildRealtimeTurnPreRequestCombinesConversationAndResponseInput(t *testing.T) {
	t.Parallel()

	event := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventResponseCreate,
		ExtraParams: map[string]json.RawMessage{
			"response": json.RawMessage(`{"input":[{"type":"message","role":"user","content":"inline input"}]}`),
		},
	}
	turnInputs := []bfws.RealtimeTurnInput{{Role: string(schemas.ChatMessageRoleUser), Summary: "conversation input"}}

	req := buildRealtimeTurnPreRequest(schemas.OpenAI, "gpt-realtime", turnInputs, nil, event)
	if len(req.ResponsesRequest.Input) != 2 {
		t.Fatalf("input length = %d, want 2", len(req.ResponsesRequest.Input))
	}
}

// TestBuildRealtimeTurnPreRequestPreservesEmptyResponseTools verifies an explicit empty tool list overrides session tools.
func TestBuildRealtimeTurnPreRequestPreservesEmptyResponseTools(t *testing.T) {
	t.Parallel()

	event := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventResponseCreate,
		ExtraParams: map[string]json.RawMessage{
			"response": json.RawMessage(`{"tools":[]}`),
		},
	}
	sessionTools := json.RawMessage(`[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`)

	req := buildRealtimeTurnPreRequest(schemas.OpenAI, "gpt-realtime", nil, sessionTools, event)
	if req.ResponsesRequest == nil || req.ResponsesRequest.Params == nil {
		t.Fatal("expected explicit empty response tools to preserve response parameters")
	}
	if req.ResponsesRequest.Params.Tools == nil {
		t.Fatal("expected explicit empty response tools to remain non-nil")
	}
	if len(req.ResponsesRequest.Params.Tools) != 0 {
		t.Fatalf("tools = %#v, want explicit empty list", req.ResponsesRequest.Params.Tools)
	}
}

func TestShouldAccumulateRealtimeOutput(t *testing.T) {
	provider := &openai.OpenAIProvider{}
	if !provider.ShouldAccumulateRealtimeOutput(schemas.RTEventResponseTextDelta) {
		t.Fatal("expected response.text.delta to accumulate output text")
	}
	if !provider.ShouldAccumulateRealtimeOutput(schemas.RTEventResponseAudioTransDelta) {
		t.Fatal("expected response.audio_transcript.delta to accumulate output transcript")
	}
	if provider.ShouldAccumulateRealtimeOutput(schemas.RTEventInputAudioTransDelta) {
		t.Fatal("did not expect input audio transcription delta to accumulate assistant output")
	}
}

func TestExtractRealtimeTurnSummary(t *testing.T) {
	event := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemCreate,
		Item: &schemas.RealtimeItem{
			Content: []byte(`[{"type":"input_text","text":"hello from realtime"}]`),
		},
	}

	got := extractRealtimeTurnSummary(event, "")
	if got != "hello from realtime" {
		t.Fatalf("extractRealtimeTurnSummary() = %q, want %q", got, "hello from realtime")
	}
}

func TestFinalizedRealtimeInputSummary(t *testing.T) {
	userCreate := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemCreate,
		Item: &schemas.RealtimeItem{
			Role:    "user",
			Content: []byte(`[{"type":"input_text","text":"hello from browser"}]`),
		},
	}
	if got := finalizedRealtimeInputSummary(userCreate); got != "hello from browser" {
		t.Fatalf("finalizedRealtimeInputSummary(user create) = %q, want %q", got, "hello from browser")
	}

	userRetrieved := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemRetrieved,
		Item: &schemas.RealtimeItem{
			Role:    "user",
			Content: []byte(`[{"type":"input_text","text":"hello from retrieved item"}]`),
		},
	}
	if got := finalizedRealtimeInputSummary(userRetrieved); got != "hello from retrieved item" {
		t.Fatalf("finalizedRealtimeInputSummary(user retrieved) = %q, want %q", got, "hello from retrieved item")
	}

	userCreated := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemCreated,
		Item: &schemas.RealtimeItem{
			Role:    "user",
			Content: []byte(`[{"type":"input_text","text":"hello from provider created item"}]`),
		},
	}
	if got := finalizedRealtimeInputSummary(userCreated); got != "hello from provider created item" {
		t.Fatalf("finalizedRealtimeInputSummary(user created) = %q, want %q", got, "hello from provider created item")
	}

	userAdded := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemAdded,
		Item: &schemas.RealtimeItem{
			Role:    "user",
			Content: []byte(`[{"type":"input_text","text":"hello from provider added item"}]`),
		},
	}
	if got := finalizedRealtimeInputSummary(userAdded); got != "hello from provider added item" {
		t.Fatalf("finalizedRealtimeInputSummary(user added) = %q, want %q", got, "hello from provider added item")
	}

	userCreatedWithoutTranscript := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemCreated,
		Item: &schemas.RealtimeItem{
			Role:    "user",
			Type:    "message",
			Content: []byte(`[{"type":"input_audio","audio":null,"transcript":null}]`),
		},
		RawData: []byte(`{"type":"conversation.item.created","item":{"type":"message","role":"user","content":[{"type":"input_audio","audio":null,"transcript":null}]}}`),
	}
	if got := finalizedRealtimeInputSummary(userCreatedWithoutTranscript); got != "" {
		t.Fatalf("finalizedRealtimeInputSummary(user created without transcript) = %q, want empty", got)
	}

	userDoneWithoutTranscript := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemDone,
		Item: &schemas.RealtimeItem{
			Role:    "user",
			Type:    "message",
			Status:  "completed",
			Content: []byte(`[{"type":"input_audio","audio":null,"transcript":null}]`),
		},
		RawData: []byte(`{"type":"conversation.item.done","item":{"type":"message","role":"user","status":"completed","content":[{"type":"input_audio","audio":null,"transcript":null}]}}`),
	}
	if got := finalizedRealtimeInputSummary(userDoneWithoutTranscript); got != realtimeMissingTranscriptText {
		t.Fatalf("finalizedRealtimeInputSummary(user done without transcript) = %q, want %q", got, realtimeMissingTranscriptText)
	}

	inputTranscript := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventInputAudioTransCompleted,
		ExtraParams: map[string]json.RawMessage{
			"transcript": json.RawMessage(`"spoken user turn"`),
		},
	}
	if got := finalizedRealtimeInputSummary(inputTranscript); got != "spoken user turn" {
		t.Fatalf("finalizedRealtimeInputSummary(input transcript) = %q, want %q", got, "spoken user turn")
	}

	emptyInputTranscript := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventInputAudioTransCompleted,
		ExtraParams: map[string]json.RawMessage{
			"transcript": json.RawMessage(`""`),
		},
		RawData: []byte(`{"type":"conversation.item.input_audio_transcription.completed","transcript":"","usage":{"total_tokens":11}}`),
	}
	if got := finalizedRealtimeInputSummary(emptyInputTranscript); got != realtimeMissingTranscriptText {
		t.Fatalf("finalizedRealtimeInputSummary(empty input transcript) = %q, want %q", got, realtimeMissingTranscriptText)
	}

	missingInputTranscript := &schemas.BifrostRealtimeEvent{
		Type:    schemas.RTEventInputAudioTransCompleted,
		RawData: []byte(`{"type":"conversation.item.input_audio_transcription.completed","usage":{"total_tokens":11}}`),
	}
	if got := finalizedRealtimeInputSummary(missingInputTranscript); got != realtimeMissingTranscriptText {
		t.Fatalf("finalizedRealtimeInputSummary(missing input transcript) = %q, want %q", got, realtimeMissingTranscriptText)
	}

	assistantCreate := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemCreate,
		Item: &schemas.RealtimeItem{
			Role:    "assistant",
			Content: []byte(`[{"type":"text","text":"assistant text"}]`),
		},
	}
	if got := finalizedRealtimeInputSummary(assistantCreate); got != "" {
		t.Fatalf("finalizedRealtimeInputSummary(assistant create) = %q, want empty", got)
	}
}

func TestFinalizedRealtimeToolOutputSummary(t *testing.T) {
	event := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemCreate,
		Item: &schemas.RealtimeItem{
			Type:   "function_call_output",
			Output: `{"nextResponse":"tool result"}`,
		},
	}
	if got := finalizedRealtimeToolOutputSummary(event); got != `{"nextResponse":"tool result"}` {
		t.Fatalf("finalizedRealtimeToolOutputSummary() = %q, want %q", got, `{"nextResponse":"tool result"}`)
	}

	retrieved := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemRetrieved,
		Item: &schemas.RealtimeItem{
			Type:   "function_call_output",
			Output: `{"nextResponse":"tool result from retrieved"}`,
		},
	}
	if got := finalizedRealtimeToolOutputSummary(retrieved); got != `{"nextResponse":"tool result from retrieved"}` {
		t.Fatalf("finalizedRealtimeToolOutputSummary(retrieved) = %q, want %q", got, `{"nextResponse":"tool result from retrieved"}`)
	}

	created := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemCreated,
		Item: &schemas.RealtimeItem{
			Type:   "function_call_output",
			Output: `{"nextResponse":"tool result from created"}`,
		},
	}
	if got := finalizedRealtimeToolOutputSummary(created); got != `{"nextResponse":"tool result from created"}` {
		t.Fatalf("finalizedRealtimeToolOutputSummary(created) = %q, want %q", got, `{"nextResponse":"tool result from created"}`)
	}

	added := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemAdded,
		Item: &schemas.RealtimeItem{
			Type:   "function_call_output",
			Output: `{"nextResponse":"tool result from added"}`,
		},
	}
	if got := finalizedRealtimeToolOutputSummary(added); got != `{"nextResponse":"tool result from added"}` {
		t.Fatalf("finalizedRealtimeToolOutputSummary(added) = %q, want %q", got, `{"nextResponse":"tool result from added"}`)
	}
}

func TestPendingRealtimeInputUpdate(t *testing.T) {
	t.Parallel()

	transcriptEvent := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventInputAudioTransCompleted,
		ExtraParams: map[string]json.RawMessage{
			"item_id":    json.RawMessage(`"item_123"`),
			"transcript": json.RawMessage(`"Hello."`),
		},
	}
	itemID, summary := pendingRealtimeInputUpdate(transcriptEvent)
	if itemID != "item_123" || summary != "Hello." {
		t.Fatalf("pendingRealtimeInputUpdate(transcript) = (%q, %q), want (%q, %q)", itemID, summary, "item_123", "Hello.")
	}

	retrievedEvent := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemRetrieved,
		Item: &schemas.RealtimeItem{
			ID:      "item_123",
			Role:    "user",
			Content: []byte(`[{"type":"input_text","text":"historical hello"}]`),
		},
	}
	itemID, summary = pendingRealtimeInputUpdate(retrievedEvent)
	if itemID != "" || summary != "" {
		t.Fatalf("pendingRealtimeInputUpdate(retrieved) = (%q, %q), want empty", itemID, summary)
	}
}

func TestPendingRealtimeToolOutputUpdate(t *testing.T) {
	t.Parallel()

	toolOutputEvent := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemDone,
		Item: &schemas.RealtimeItem{
			ID:     "item_tool_123",
			Type:   "function_call_output",
			Output: `{"nextResponse":"tool result"}`,
		},
	}
	itemID, summary := pendingRealtimeToolOutputUpdate(toolOutputEvent)
	if itemID != "item_tool_123" || summary != `{"nextResponse":"tool result"}` {
		t.Fatalf("pendingRealtimeToolOutputUpdate(done) = (%q, %q), want (%q, %q)", itemID, summary, "item_tool_123", `{"nextResponse":"tool result"}`)
	}

	retrievedToolOutputEvent := &schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventConversationItemRetrieved,
		Item: &schemas.RealtimeItem{
			ID:     "item_tool_123",
			Type:   "function_call_output",
			Output: `{"nextResponse":"historical tool result"}`,
		},
	}
	itemID, summary = pendingRealtimeToolOutputUpdate(retrievedToolOutputEvent)
	if itemID != "" || summary != "" {
		t.Fatalf("pendingRealtimeToolOutputUpdate(retrieved) = (%q, %q), want empty", itemID, summary)
	}
}

func TestRealtimeSessionDedupeNestedRawEvents(t *testing.T) {
	t.Parallel()

	session := bfws.NewSession(nil)
	firstRaw := `{"type":"conversation.item.created","item":{"id":"item_tool_123","type":"function_call_output","output":"{\"nextResponse\":\"tool result\"}"}}`
	laterRaw := `{"type":"conversation.item.done","item":{"id":"item_tool_123","type":"function_call_output","output":"{\"nextResponse\":\"tool result\"}"}}`

	session.RecordRealtimeToolOutput("item_tool_123", `{"nextResponse":"tool result"}`, firstRaw)
	session.RecordRealtimeToolOutput("item_tool_123", `{"nextResponse":"tool result"}`, laterRaw)

	inputs := session.ConsumeRealtimeTurnInputs()
	if len(inputs) != 1 {
		t.Fatalf("len(inputs) = %d, want 1", len(inputs))
	}
	// Same-itemID updates replace raw with the latest event — later events
	// (e.g. conversation.item.done) carry the same or more complete data.
	if inputs[0].Raw != laterRaw {
		t.Fatalf("Raw = %q, want latest raw event", inputs[0].Raw)
	}
}

func TestBuildRealtimeTurnPostResponseUsesFullResponseDonePayload(t *testing.T) {
	rawRequest := `{"type":"conversation.item.input_audio_transcription.completed","transcript":""}`
	rawResponse := []byte(`{
		"type":"response.done",
		"response":{
			"output":[
				{
					"id":"item_message_123",
					"type":"message",
					"content":[
						{
							"type":"audio",
							"transcript":"assistant turn text"
						}
					]
				}
			],
			"usage":{
				"total_tokens":26,
				"input_tokens":17,
				"output_tokens":9,
				"input_token_details":{
					"text_tokens":12,
					"audio_tokens":5,
					"image_tokens":0,
					"cached_tokens":4
				},
				"output_token_details":{
					"text_tokens":7,
					"audio_tokens":2
				}
			}
		}
	}`)

	resp := buildRealtimeTurnPostResponse(&openai.OpenAIProvider{}, schemas.OpenAI, "gpt-4o-realtime-preview-2025-06-03", rawRequest, rawResponse, "", 4321, false, nil)
	if resp == nil || resp.ResponsesResponse == nil {
		t.Fatal("expected realtime post response to be built")
	}
	if resp.ResponsesResponse.ExtraFields.PricingRequestType != "" {
		t.Fatalf("PricingRequestType = %q, want empty for normal realtime", resp.ResponsesResponse.ExtraFields.PricingRequestType)
	}
	if resp.ResponsesResponse.ExtraFields.Latency != 4321 {
		t.Fatalf("Latency = %d, want %d", resp.ResponsesResponse.ExtraFields.Latency, 4321)
	}
	if resp.ResponsesResponse.Usage == nil || resp.ResponsesResponse.Usage.InputTokens != 17 || resp.ResponsesResponse.Usage.OutputTokens != 9 || resp.ResponsesResponse.Usage.TotalTokens != 26 {
		t.Fatalf("Usage = %+v, want input=17 output=9 total=26", resp.ResponsesResponse.Usage)
	}
	if len(resp.ResponsesResponse.Output) != 1 {
		t.Fatalf("len(Output) = %d, want 1", len(resp.ResponsesResponse.Output))
	}
	if resp.ResponsesResponse.Output[0].Content == nil || resp.ResponsesResponse.Output[0].Content.ContentStr == nil || *resp.ResponsesResponse.Output[0].Content.ContentStr != "assistant turn text" {
		t.Fatalf("Output[0].Content = %+v, want assistant turn text", resp.ResponsesResponse.Output[0].Content)
	}
	if got, ok := resp.ResponsesResponse.ExtraFields.RawRequest.(string); !ok || got != rawRequest {
		t.Fatalf("RawRequest = %#v, want %q", resp.ResponsesResponse.ExtraFields.RawRequest, rawRequest)
	}
	if got, ok := resp.ResponsesResponse.ExtraFields.RawResponse.(string); !ok || got == "" {
		t.Fatalf("RawResponse = %#v, want raw response string", resp.ResponsesResponse.ExtraFields.RawResponse)
	}
}

func TestBuildRealtimeTurnPostResponseMergesTextAndToolCalls(t *testing.T) {
	rawResponse := []byte(`{
		"type":"response.done",
		"response":{
			"output":[
				{
					"id":"item_message_123",
					"type":"message",
					"content":[{"type":"text","text":"assistant text"}]
				},
				{
					"id":"item_call_123",
					"type":"function_call",
					"call_id":"call_123",
					"name":"lookup_weather",
					"arguments":"{\"city\":\"SF\"}"
				}
			]
		}
	}`)

	resp := buildRealtimeTurnPostResponse(&openai.OpenAIProvider{}, schemas.OpenAI, "gpt-realtime", "", rawResponse, "", 123, false, nil)
	if resp == nil || resp.ResponsesResponse == nil {
		t.Fatal("expected realtime post response")
	}
	if len(resp.ResponsesResponse.Output) != 2 {
		t.Fatalf("len(Output) = %d, want 2", len(resp.ResponsesResponse.Output))
	}
	if resp.ResponsesResponse.Output[0].Type == nil || *resp.ResponsesResponse.Output[0].Type != schemas.ResponsesMessageTypeMessage {
		t.Fatalf("Output[0].Type = %#v, want message", resp.ResponsesResponse.Output[0].Type)
	}
	toolOutput := resp.ResponsesResponse.Output[1]
	if toolOutput.Type == nil || *toolOutput.Type != schemas.ResponsesMessageTypeFunctionCall {
		t.Fatalf("Output[1].Type = %#v, want function_call", toolOutput.Type)
	}
	if toolOutput.ResponsesToolMessage == nil || toolOutput.ResponsesToolMessage.Name == nil || *toolOutput.ResponsesToolMessage.Name != "lookup_weather" {
		t.Fatalf("tool name = %#v, want lookup_weather", toolOutput.ResponsesToolMessage)
	}
	if toolOutput.CallID == nil || *toolOutput.CallID != "call_123" {
		t.Fatalf("CallID = %#v, want call_123", toolOutput.CallID)
	}
}

func TestFinalizeRealtimeTurnHooksWithErrorCompletesActiveHooks(t *testing.T) {
	t.Parallel()

	session := bfws.NewSession(nil)
	session.SetProviderSessionID("sess_provider_123")
	session.AddRealtimeInput("hello from user", `{"type":"conversation.item.added"}`)
	session.AppendRealtimeOutputText("partial assistant output")

	var (
		capturedResp *schemas.BifrostResponse
		capturedErr  *schemas.BifrostError
		cleanedUp    bool
	)
	session.SetRealtimeTurnHooks(&bfws.RealtimeTurnPluginState{
		RequestID: "req_realtime_123",
		StartedAt: time.Now().Add(-time.Second),
		PreHookValues: map[any]any{
			schemas.BifrostContextKeyGovernanceVirtualKeyID: "vk_123",
		},
		PostHookRunner: func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			capturedResp = result
			capturedErr = err
			return result, nil
		},
		Cleanup: func() {
			cleanedUp = true
		},
	})

	rawResponse := []byte(`{"type":"error","error":{"type":"server_error","message":"Virtual key is required."}}`)
	postErr := finalizeRealtimeTurnHooksWithError(
		nil,
		nil,
		session,
		schemas.OpenAI,
		"gpt-realtime",
		nil,
		schemas.RTEventError,
		rawResponse,
		newRealtimeWireBifrostError(401, "server_error", "Virtual key is required."),
	)
	if postErr != nil {
		t.Fatalf("finalizeRealtimeTurnHooksWithError() post error = %v, want nil", postErr)
	}
	if capturedResp != nil {
		t.Fatalf("captured response = %#v, want nil", capturedResp)
	}
	if capturedErr == nil {
		t.Fatal("expected captured error")
	}
	if capturedErr.ExtraFields.RequestType != schemas.RealtimeRequest {
		t.Fatalf("request type = %q, want %q", capturedErr.ExtraFields.RequestType, schemas.RealtimeRequest)
	}
	if capturedErr.ExtraFields.Provider != schemas.OpenAI {
		t.Fatalf("provider = %q, want %q", capturedErr.ExtraFields.Provider, schemas.OpenAI)
	}
	if capturedErr.ExtraFields.OriginalModelRequested != "gpt-realtime" {
		t.Fatalf("model requested = %q, want %q", capturedErr.ExtraFields.OriginalModelRequested, "gpt-realtime")
	}
	rawRequest, ok := capturedErr.ExtraFields.RawRequest.(string)
	if !ok || rawRequest == "" {
		t.Fatalf("raw request = %#v, want non-empty string", capturedErr.ExtraFields.RawRequest)
	}
	rawResp, ok := capturedErr.ExtraFields.RawResponse.(json.RawMessage)
	if !ok || string(rawResp) != string(rawResponse) {
		t.Fatalf("raw response = %#v, want %s", capturedErr.ExtraFields.RawResponse, string(rawResponse))
	}
	if session.PeekRealtimeTurnHooks() != nil {
		t.Fatal("expected active hooks to be cleared")
	}
	if got := session.ConsumeRealtimeTurnInputs(); len(got) != 0 {
		t.Fatalf("remaining turn inputs = %d, want 0", len(got))
	}
	if got := session.ConsumeRealtimeOutputText(); got != "" {
		t.Fatalf("remaining output text = %q, want empty", got)
	}
	if !cleanedUp {
		t.Fatal("expected realtime hook cleanup to run")
	}
}

func TestNewBifrostErrorFromRealtimeErrorCarriesRealtimeMetadata(t *testing.T) {
	t.Parallel()

	rawResponse := []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"invalid_request_error","message":"bad request","param":"session.type"}}`)
	bifrostErr := newBifrostErrorFromRealtimeError(
		schemas.OpenAI,
		"gpt-realtime",
		rawResponse,
		&schemas.RealtimeError{
			Type:    "invalid_request_error",
			Code:    "invalid_request_error",
			Message: "bad request",
			Param:   "session.type",
		},
	)
	if bifrostErr == nil {
		t.Fatal("expected bifrost error")
	}
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
		t.Fatalf("status code = %#v, want 400", bifrostErr.StatusCode)
	}
	if bifrostErr.ExtraFields.RequestType != schemas.RealtimeRequest {
		t.Fatalf("request type = %q, want %q", bifrostErr.ExtraFields.RequestType, schemas.RealtimeRequest)
	}
	if bifrostErr.ExtraFields.Provider != schemas.OpenAI {
		t.Fatalf("provider = %q, want %q", bifrostErr.ExtraFields.Provider, schemas.OpenAI)
	}
	if bifrostErr.ExtraFields.OriginalModelRequested != "gpt-realtime" {
		t.Fatalf("model requested = %q, want %q", bifrostErr.ExtraFields.OriginalModelRequested, "gpt-realtime")
	}
	rawResp, ok := bifrostErr.ExtraFields.RawResponse.(json.RawMessage)
	if !ok || string(rawResp) != string(rawResponse) {
		t.Fatalf("raw response = %#v, want %s", bifrostErr.ExtraFields.RawResponse, string(rawResponse))
	}
	if bifrostErr.Error == nil || bifrostErr.Error.Param != "session.type" {
		t.Fatalf("error param = %#v, want session.type", bifrostErr.Error)
	}
}

// TestFinalizeRealtimeTurnHooksMarksVoiceLiveTurns pins that a turn on a session the provider opened on
// Azure Voice Live reaches the post-hooks marked for the model's _voice_live rates, with the Azure
// voice's output audio counted as Standard Speech, and that other sessions are left unmarked.
func TestFinalizeRealtimeTurnHooksMarksVoiceLiveTurns(t *testing.T) {
	t.Parallel()
	rawResponse := []byte(`{"type":"response.done","response":{"id":"resp_1","status":"completed","output":[],"usage":{"total_tokens":136,"input_tokens":70,"output_tokens":66,"input_token_details":{"text_tokens":20,"audio_tokens":50},"output_token_details":{"text_tokens":14,"audio_tokens":52}}}}`)
	for _, tc := range []struct {
		name               string
		voiceLive          bool
		wantSurface        schemas.PricingSurface
		wantOutputStandard int
	}{
		{name: "voice live session", voiceLive: true, wantSurface: schemas.PricingSurfaceVoiceLive, wantOutputStandard: 52},
		{name: "azure openai session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baseCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.voiceLive {
				baseCtx.SetValue(schemas.BifrostContextKeyRealtimePricingSurface, schemas.PricingSurfaceVoiceLive)
			}
			session := bfws.NewSession(nil)
			update, err := schemas.ParseRealtimeEvent([]byte(`{"type":"session.update","session":{"voice":{"name":"en-US-AvaNeural","type":"azure-standard"}}}`))
			if err != nil {
				t.Fatalf("ParseRealtimeEvent: %v", err)
			}
			updateRealtimeSessionFromEvent(session, update)
			var captured *schemas.BifrostResponse
			session.SetRealtimeTurnHooks(&bfws.RealtimeTurnPluginState{
				RequestID: "req_voice_live",
				StartedAt: time.Now(),
				PostHookRunner: func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					captured = result
					return result, nil
				},
			})

			if postErr := finalizeRealtimeTurnHooks(&bifrost.Bifrost{}, baseCtx, session, &openai.OpenAIProvider{}, schemas.Azure, "gpt-realtime", nil, rawResponse, "", schemas.RTEventResponseDone, false); postErr != nil {
				t.Fatalf("finalizeRealtimeTurnHooks: %v", postErr.Error.Message)
			}
			if captured == nil || captured.ResponsesResponse == nil || captured.ResponsesResponse.Usage == nil {
				t.Fatalf("post-hooks got %#v, want a response with usage", captured)
			}
			r := captured.ResponsesResponse
			if r.ExtraFields.PricingSurface != tc.wantSurface {
				t.Errorf("pricing surface = %q, want %q", r.ExtraFields.PricingSurface, tc.wantSurface)
			}
			if got := r.Usage.OutputTokensDetails.StandardSpeechAudioTokens; got != tc.wantOutputStandard {
				t.Errorf("output standard speech audio tokens = %d, want %d", got, tc.wantOutputStandard)
			}
			if got := r.Usage.InputTokensDetails.StandardSpeechAudioTokens; got != 0 {
				t.Errorf("input standard speech audio tokens = %d, want 0 for a realtime model", got)
			}
		})
	}
}
