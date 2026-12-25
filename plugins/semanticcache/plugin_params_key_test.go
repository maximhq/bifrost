package semanticcache

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
)

func imageIdentityRequest(params *schemas.ImageGenerationParameters) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ImageGenerationRequest,
		ImageGenerationRequest: &schemas.BifrostImageGenerationRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-image-1",
			Input:    &schemas.ImageGenerationInput{Prompt: "A red apple on a wooden table"},
			Params:   params,
		},
	}
}

func speechIdentityRequest(params *schemas.SpeechParameters) *schemas.BifrostRequest {
	if params != nil && params.VoiceConfig == nil {
		params.VoiceConfig = &schemas.SpeechVoiceInput{Voice: schemas.Ptr("alloy")}
	}
	return &schemas.BifrostRequest{
		RequestType: schemas.SpeechRequest,
		SpeechRequest: &schemas.BifrostSpeechRequest{
			Provider: schemas.OpenAI,
			Model:    "tts-1",
			Input:    &schemas.SpeechInput{Input: "Semantic cache wiring."},
			Params:   params,
		},
	}
}

func transcriptionIdentityRequest(params *schemas.TranscriptionParameters) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.TranscriptionRequest,
		TranscriptionRequest: &schemas.BifrostTranscriptionRequest{
			Provider: schemas.OpenAI,
			Model:    "whisper-1",
			Input:    &schemas.TranscriptionInput{File: []byte("fake-audio-bytes")},
			Params:   params,
		},
	}
}

// answerForTest is the response a provider would send back for req, with no content of its own.
func answerForTest(req *schemas.BifrostRequest) *schemas.BifrostResponse {
	res := &schemas.BifrostResponse{}
	switch req.RequestType {
	case schemas.ChatCompletionRequest:
		res.ChatResponse = &schemas.BifrostChatResponse{}
		res.ChatResponse.ExtraFields.RequestType = req.RequestType
	case schemas.ResponsesRequest:
		res.ResponsesResponse = &schemas.BifrostResponsesResponse{}
		res.ResponsesResponse.ExtraFields.RequestType = req.RequestType
	case schemas.ImageGenerationRequest:
		res.ImageGenerationResponse = &schemas.BifrostImageGenerationResponse{Data: []schemas.ImageData{{B64JSON: "aW1hZ2U="}}}
		res.ImageGenerationResponse.ExtraFields.RequestType = req.RequestType
	case schemas.SpeechRequest:
		res.SpeechResponse = &schemas.BifrostSpeechResponse{Audio: []byte("audio")}
		res.SpeechResponse.ExtraFields.RequestType = req.RequestType
	case schemas.TranscriptionRequest:
		res.TranscriptionResponse = &schemas.BifrostTranscriptionResponse{Text: "hello"}
		res.TranscriptionResponse.ExtraFields.RequestType = req.RequestType
	}
	return res
}

func rawJSON(s string) json.RawMessage { return json.RawMessage(s) }

type paramsKeyCase struct {
	name string
	a, b *schemas.BifrostRequest
}

func chatParamsCase(name string, a, b *schemas.ChatParameters) paramsKeyCase {
	return paramsKeyCase{"chat " + name, chatIdentityRequest(a), chatIdentityRequest(b)}
}

func responsesParamsCase(name string, a, b *schemas.ResponsesParameters) paramsKeyCase {
	return paramsKeyCase{"responses " + name, responsesIdentityRequest(a), responsesIdentityRequest(b)}
}

func imageParamsCase(name string, a, b *schemas.ImageGenerationParameters) paramsKeyCase {
	return paramsKeyCase{"image " + name, imageIdentityRequest(a), imageIdentityRequest(b)}
}

func speechParamsCase(name string, a, b *schemas.SpeechParameters) paramsKeyCase {
	return paramsKeyCase{"speech " + name, speechIdentityRequest(a), speechIdentityRequest(b)}
}

func transcriptionParamsCase(name string, a, b *schemas.TranscriptionParameters) paramsKeyCase {
	return paramsKeyCase{"transcription " + name, transcriptionIdentityRequest(a), transcriptionIdentityRequest(b)}
}

// paramsKeySeparatedCases are request pairs that differ in one param the provider reads and that
// changes what comes back, so they must not share an entry.
func paramsKeySeparatedCases() []paramsKeyCase {
	jsonSchemaFormat := func(required string) *schemas.ChatParameters {
		var format interface{} = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "invoice",
				"strict": true,
				"schema": map[string]any{"type": "object", "required": []any{required}},
			},
		}
		return &schemas.ChatParameters{ResponseFormat: &format}
	}
	enumFormat := func(value json.Number) *schemas.ChatParameters {
		var format interface{} = map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": "id", "schema": map[string]any{"type": "integer", "enum": []any{value}}},
		}
		return &schemas.ChatParameters{ResponseFormat: &format}
	}
	taskBudget := func(total int, remaining *int) *schemas.ChatParameters {
		return &schemas.ChatParameters{TaskBudget: &schemas.ChatTaskBudget{Type: "tokens", Total: total, Remaining: remaining}}
	}
	contextManagement := func(raw string) *schemas.ChatParameters {
		return &schemas.ChatParameters{ContextManagement: rawJSON(raw)}
	}
	responsesContextManagement := func(raw string) *schemas.ResponsesParameters {
		return &schemas.ResponsesParameters{ContextManagement: rawJSON(raw)}
	}
	accessPrograms := func(cyber *string, unknown map[string]json.RawMessage) *schemas.ResponsesParameters {
		return &schemas.ResponsesParameters{AccessPrograms: &schemas.AccessPrograms{Cyber: cyber, Unknown: unknown}}
	}
	clearToolUses := `{"edits":[{"type":"clear_tool_uses_20250919"}]}`
	clearThinking := `{"edits":[{"type":"clear_thinking_20251015"}]}`

	return []paramsKeyCase{
		chatParamsCase("include_server_side_tool_invocations unset vs true", &schemas.ChatParameters{}, &schemas.ChatParameters{IncludeServerSideToolInvocations: schemas.Ptr(true)}),
		chatParamsCase("include_server_side_tool_invocations true vs false", &schemas.ChatParameters{IncludeServerSideToolInvocations: schemas.Ptr(true)}, &schemas.ChatParameters{IncludeServerSideToolInvocations: schemas.Ptr(false)}),
		chatParamsCase("include_server_side_tool_invocations unset vs false", &schemas.ChatParameters{}, &schemas.ChatParameters{IncludeServerSideToolInvocations: schemas.Ptr(false)}),
		chatParamsCase("task_budget total", taskBudget(20000, nil), taskBudget(40000, nil)),
		chatParamsCase("task_budget remaining", taskBudget(20000, nil), taskBudget(20000, schemas.Ptr(5000))),
		chatParamsCase("task_budget unset vs zero", &schemas.ChatParameters{}, &schemas.ChatParameters{TaskBudget: &schemas.ChatTaskBudget{}}),
		chatParamsCase("context_management edit", contextManagement(clearToolUses), contextManagement(clearThinking)),
		chatParamsCase("context_management unset vs set", &schemas.ChatParameters{}, contextManagement(clearToolUses)),
		chatParamsCase("context_management unset vs null", &schemas.ChatParameters{}, contextManagement("null")),
		chatParamsCase("context_management integer above 2^53", contextManagement(`{"edits":[{"type":"compact_20260112","trigger":{"type":"input_tokens","value":9007199254740992}}]}`), contextManagement(`{"edits":[{"type":"compact_20260112","trigger":{"type":"input_tokens","value":9007199254740993}}]}`)),
		chatParamsCase("inference_geo us vs global", &schemas.ChatParameters{InferenceGeo: schemas.Ptr("us")}, &schemas.ChatParameters{InferenceGeo: schemas.Ptr("global")}),
		chatParamsCase("inference_geo unset vs set", &schemas.ChatParameters{}, &schemas.ChatParameters{InferenceGeo: schemas.Ptr("us")}),
		chatParamsCase("response_format schema", jsonSchemaFormat("vendor"), jsonSchemaFormat("total")),
		chatParamsCase("response_format integer above 2^53", enumFormat("9007199254740992"), enumFormat("9007199254740993")),

		responsesParamsCase("include_server_side_tool_invocations unset vs true", &schemas.ResponsesParameters{}, &schemas.ResponsesParameters{IncludeServerSideToolInvocations: schemas.Ptr(true)}),
		responsesParamsCase("include_server_side_tool_invocations true vs false", &schemas.ResponsesParameters{IncludeServerSideToolInvocations: schemas.Ptr(true)}, &schemas.ResponsesParameters{IncludeServerSideToolInvocations: schemas.Ptr(false)}),
		responsesParamsCase("context_management edit", responsesContextManagement(clearToolUses), responsesContextManagement(clearThinking)),
		responsesParamsCase("context_management unset vs set", &schemas.ResponsesParameters{}, responsesContextManagement(clearToolUses)),
		responsesParamsCase("access_programs cyber", accessPrograms(schemas.Ptr("standard"), nil), accessPrograms(schemas.Ptr("daybreak_red"), nil)),
		responsesParamsCase("access_programs unset vs set", &schemas.ResponsesParameters{}, accessPrograms(schemas.Ptr("standard"), nil)),
		responsesParamsCase("access_programs unknown member", accessPrograms(nil, map[string]json.RawMessage{"bio": rawJSON(`"standard"`)}), accessPrograms(nil, map[string]json.RawMessage{"bio": rawJSON(`"elevated"`)})),

		imageParamsCase("aspect_ratio", &schemas.ImageGenerationParameters{AspectRatio: schemas.Ptr("1:1")}, &schemas.ImageGenerationParameters{AspectRatio: schemas.Ptr("16:9")}),
		imageParamsCase("aspect_ratio unset vs set", &schemas.ImageGenerationParameters{}, &schemas.ImageGenerationParameters{AspectRatio: schemas.Ptr("1:1")}),
		imageParamsCase("type", &schemas.ImageGenerationParameters{}, &schemas.ImageGenerationParameters{Type: schemas.Ptr("vectorize")}),

		speechParamsCase("language_code", &schemas.SpeechParameters{LanguageCode: schemas.Ptr("en")}, &schemas.SpeechParameters{LanguageCode: schemas.Ptr("fr")}),
		speechParamsCase("language_code unset vs empty", &schemas.SpeechParameters{}, &schemas.SpeechParameters{LanguageCode: schemas.Ptr("")}),
		speechParamsCase("with_timestamps true vs false", &schemas.SpeechParameters{WithTimestamps: schemas.Ptr(true)}, &schemas.SpeechParameters{WithTimestamps: schemas.Ptr(false)}),
		speechParamsCase("with_timestamps unset vs true", &schemas.SpeechParameters{}, &schemas.SpeechParameters{WithTimestamps: schemas.Ptr(true)}),

		transcriptionParamsCase("temperature", &schemas.TranscriptionParameters{Temperature: schemas.Ptr(0.0)}, &schemas.TranscriptionParameters{Temperature: schemas.Ptr(0.7)}),
		transcriptionParamsCase("temperature unset vs zero", &schemas.TranscriptionParameters{}, &schemas.TranscriptionParameters{Temperature: schemas.Ptr(0.0)}),
	}
}

// paramsKeySharedCases are request pairs that differ only in something that does not change what
// comes back, so they must keep sharing an entry.
func paramsKeySharedCases() []paramsKeyCase {
	contextManagement := func(raw string) *schemas.ChatParameters {
		return &schemas.ChatParameters{ContextManagement: rawJSON(raw)}
	}
	responseFormat := func(format interface{}) *schemas.ChatParameters {
		return &schemas.ChatParameters{ResponseFormat: &format}
	}
	chatMetadata := map[string]any{"trace": "a"}
	otherChatMetadata := map[string]any{"trace": "b"}
	responsesMetadata := map[string]any{"trace": "a"}
	otherResponsesMetadata := map[string]any{"trace": "b"}

	return []paramsKeyCase{
		chatParamsCase("context_management key order and whitespace",
			contextManagement(`{"edits":[{"type":"compact_20260112","trigger":{"type":"input_tokens","value":50000}}],"x":1}`),
			contextManagement(`{ "x": 1, "edits": [ { "trigger": { "value": 50000, "type": "input_tokens" }, "type": "compact_20260112" } ] }`)),
		chatParamsCase("context_management unset vs empty", &schemas.ChatParameters{}, contextManagement("")),
		chatParamsCase("response_format key order",
			responseFormat(map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "invoice", "strict": true}}),
			responseFormat(map[string]any{"json_schema": map[string]any{"strict": true, "name": "invoice"}, "type": "json_schema"})),
		chatParamsCase("prediction", &schemas.ChatParameters{Prediction: &schemas.ChatPrediction{Type: "content", Content: "draft one"}}, &schemas.ChatParameters{Prediction: &schemas.ChatPrediction{Type: "content", Content: "draft two"}}),
		chatParamsCase("metadata", &schemas.ChatParameters{Metadata: &chatMetadata}, &schemas.ChatParameters{Metadata: &otherChatMetadata}),
		chatParamsCase("speed", &schemas.ChatParameters{Speed: schemas.Ptr("fast")}, &schemas.ChatParameters{}),
		chatParamsCase("prompt_cache_retention", &schemas.ChatParameters{PromptCacheRetention: schemas.Ptr("24h")}, &schemas.ChatParameters{PromptCacheRetention: schemas.Ptr("in_memory")}),
		chatParamsCase("cache_control", &schemas.ChatParameters{CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}}, &schemas.ChatParameters{}),

		responsesParamsCase("background_options", &schemas.ResponsesParameters{BackgroundOptions: &schemas.ResponsesBackgroundOptions{CompletionWindow: schemas.Ptr("soonest"), ContinuationID: schemas.Ptr("run-a")}}, &schemas.ResponsesParameters{BackgroundOptions: &schemas.ResponsesBackgroundOptions{CompletionWindow: schemas.Ptr("8h"), ContinuationID: schemas.Ptr("run-b")}}),
		responsesParamsCase("context_management key order", &schemas.ResponsesParameters{ContextManagement: rawJSON(`{"a":1,"b":2}`)}, &schemas.ResponsesParameters{ContextManagement: rawJSON(`{"b":2,"a":1}`)}),
		responsesParamsCase("metadata", &schemas.ResponsesParameters{Metadata: &responsesMetadata}, &schemas.ResponsesParameters{Metadata: &otherResponsesMetadata}),
		responsesParamsCase("prompt_cache_retention", &schemas.ResponsesParameters{PromptCacheRetention: schemas.Ptr("24h")}, &schemas.ResponsesParameters{PromptCacheRetention: schemas.Ptr("in_memory")}),
		responsesParamsCase("user", &schemas.ResponsesParameters{User: schemas.Ptr("user-a")}, &schemas.ResponsesParameters{User: schemas.Ptr("user-b")}),

		speechParamsCase("enable_logging", &schemas.SpeechParameters{EnableLogging: schemas.Ptr(true)}, &schemas.SpeechParameters{EnableLogging: schemas.Ptr(false)}),
		speechParamsCase("optimize_streaming_latency", &schemas.SpeechParameters{OptimizeStreamingLatency: schemas.Ptr(true)}, &schemas.SpeechParameters{}),
	}
}

func TestParamsHashKeysParamsThatChangeTheAnswer(t *testing.T) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	for _, tt := range paramsKeySeparatedCases() {
		t.Run(tt.name, func(t *testing.T) {
			assertCacheIdentityDiffers(t, plugin, tt.name, tt.a, tt.b)
		})
	}
}

func TestParamsHashIgnoresParamsThatDoNotChangeTheAnswer(t *testing.T) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	for _, tt := range paramsKeySharedCases() {
		t.Run(tt.name, func(t *testing.T) {
			if first, second := cacheIdentityForTest(t, plugin, tt.a), cacheIdentityForTest(t, plugin, tt.b); first != second {
				t.Errorf("%s must keep one cache identity, got params %s vs %s", tt.name, first.params, second.params)
			}
		})
	}
}

// A request that sets none of the newly keyed params keeps the metadata it had, so its entries
// do not miss after the upgrade.
func TestParamsHashLeavesUnsetParamsOutOfTheKey(t *testing.T) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	tests := []struct {
		name string
		req  *schemas.BifrostRequest
		want []string
	}{
		{"chat", chatIdentityRequest(&schemas.ChatParameters{Temperature: schemas.Ptr(0.0)}), []string{"request_family", "stream", "temperature"}},
		{"responses", responsesIdentityRequest(&schemas.ResponsesParameters{Temperature: schemas.Ptr(0.0)}), []string{"request_family", "stream", "temperature"}},
		{"image", imageIdentityRequest(&schemas.ImageGenerationParameters{N: schemas.Ptr(1)}), []string{"n", "request_family", "stream"}},
		{"speech", speechIdentityRequest(&schemas.SpeechParameters{ResponseFormat: "mp3"}), []string{"request_family", "response_format", "stream", "voice"}},
		{"transcription", transcriptionIdentityRequest(&schemas.TranscriptionParameters{Language: schemas.Ptr("en")}), []string{"language", "request_family", "stream"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metadata, err := plugin.buildRequestMetadataForCaching(plugin.createCacheState("req"), tt.req)
			if err != nil {
				t.Fatalf("buildRequestMetadataForCaching failed: %v", err)
			}
			got := make([]string, 0, len(metadata))
			for key := range metadata {
				got = append(got, key)
			}
			sort.Strings(got)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("metadata keys = %v, want %v", got, tt.want)
			}
		})
	}
}

// Two requests that differ in one param must not share an entry, and the same request must keep
// hitting its own, through the hooks a request really goes through.
func TestPreLLMHookKeepsRequestsThatDifferInOneParamApart(t *testing.T) {
	run := func(t *testing.T, cases []paramsKeyCase, wantShared bool) {
		for _, tt := range cases {
			t.Run(tt.name, func(t *testing.T) {
				plugin := &Plugin{
					store:  newDirectFastPathStore(),
					config: getDefaultTestConfig(),
					logger: bifrost.NewDefaultLogger(schemas.LogLevelError),
				}
				ctx := CreateContextWithCacheKeyAndType(t, "", CacheTypeDirect)
				if _, shortCircuit, err := plugin.PreLLMHook(ctx, tt.a); err != nil || shortCircuit != nil {
					t.Fatalf("first request: err=%v, short circuit=%v, want a miss", err, shortCircuit != nil)
				}
				if _, _, err := plugin.PostLLMHook(ctx, answerForTest(tt.a), nil); err != nil {
					t.Fatalf("PostLLMHook failed: %v", err)
				}
				plugin.WaitForPendingOperations()

				_, shortCircuit, err := plugin.PreLLMHook(CreateContextWithCacheKeyAndType(t, "", CacheTypeDirect), tt.a)
				if err != nil || shortCircuit == nil {
					t.Fatalf("the stored request must hit its own entry: err=%v, short circuit=%v", err, shortCircuit != nil)
				}
				_, shortCircuit, err = plugin.PreLLMHook(CreateContextWithCacheKeyAndType(t, "", CacheTypeDirect), tt.b)
				if err != nil {
					t.Fatalf("PreLLMHook failed: %v", err)
				}
				if shared := shortCircuit != nil; shared != wantShared {
					t.Errorf("second request served from the first one's entry = %v, want %v", shared, wantShared)
				}
			})
		}
	}
	t.Run("differ", func(t *testing.T) { run(t, paramsKeySeparatedCases(), false) })
	t.Run("same", func(t *testing.T) { run(t, paramsKeySharedCases(), true) })
}

// A structured param the key cannot marshal must fail the hash, so the request skips the cache
// and is never served another request's entry.
func TestParamsHashFailsClosedOnAParamItCannotMarshal(t *testing.T) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	tests := []struct {
		name string
		req  *schemas.BifrostRequest
	}{
		{"chat context_management", chatIdentityRequest(&schemas.ChatParameters{ContextManagement: rawJSON(`{"edits":`)})},
		{"responses context_management", responsesIdentityRequest(&schemas.ResponsesParameters{ContextManagement: rawJSON(`{"edits":`)})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metadata, err := plugin.buildRequestMetadataForCaching(plugin.createCacheState("req"), tt.req)
			if err != nil {
				t.Fatalf("buildRequestMetadataForCaching failed: %v", err)
			}
			if _, err := hashMap(metadata); err == nil {
				t.Error("hashMap must fail for a param that cannot be marshaled")
			}
		})
	}
}
