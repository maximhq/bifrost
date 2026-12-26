package schemas

import (
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAnthropicBillingHeaderExtraction(t *testing.T) {
	header := "x-anthropic-billing-header: cc_version=2.1.270.42c; cc_entrypoint=cli; cch=12345;"
	for _, tc := range []struct {
		name, text string
		strip      bool
	}{
		{"metadata", header, true},
		{"whitespace", " \n" + header + "\n", true},
		{"future field", "x-anthropic-billing-header: cc_version=2.1.270.abc; future=value;", true},
		{"ordinary text", "Keep these instructions.", false},
		{"quoted header", "Discuss " + header, false},
		{"mixed multiline", header + "\nKeep these instructions.", false},
		{"mixed same line", header + " Keep these instructions.", false},
	} {
		for _, shape := range []string{"string", "blocks"} {
			t.Run(tc.name+"/"+shape, func(t *testing.T) {
				content := &ResponsesMessageContent{ContentStr: &tc.text}
				if shape == "blocks" {
					content = &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{Type: ResponsesInputMessageContentBlockTypeText, Text: &tc.text}}}
				}
				r := &BifrostResponsesRequest{Input: []ResponsesMessage{
					{Role: Ptr(ResponsesInputMessageRoleSystem), Content: content},
					{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: &tc.text}},
				}, RawRequestBody: []byte("original raw body")}
				before, err := MarshalSorted(r)
				require.NoError(t, err)
				r.ExtractAnthropicBillingHeader()
				r.ExtractAnthropicBillingHeader() // Repeated normalization is harmless.
				if tc.strip {
					require.Len(t, r.Input, 1)
					assert.Equal(t, ResponsesInputMessageRoleUser, *r.Input[0].Role)
					assert.Equal(t, tc.text, *r.Input[0].Content.ContentStr)
				} else {
					assert.Nil(t, r.anthropicBillingHeader)
					require.Len(t, r.Input, 2)
				}
				assert.Equal(t, "original raw body", string(r.RawRequestBody))
				restored := r.WithAnthropicBillingHeader()
				after, err := MarshalSorted(restored)
				require.NoError(t, err)
				assert.Equal(t, string(before), string(after))
				assert.Same(t, restored, restored.WithAnthropicBillingHeader())
			})
		}
	}
}

// TestAnthropicBillingHeaderAfterEffortOnlyItems covers a header that follows leading
// effort-only system items (per-message output_config). Those items carry no prompt text,
// so the header is still the leading system content: it is stripped and restored in place.
func TestAnthropicBillingHeaderAfterEffortOnlyItems(t *testing.T) {
	header := "x-anthropic-billing-header: cc_version=2.1.286; cc_entrypoint=cli;"
	effortOnly := func(effort string) ResponsesMessage {
		return ResponsesMessage{
			Role:         Ptr(ResponsesInputMessageRoleSystem),
			Content:      &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{}},
			OutputConfig: &ResponsesMessageOutputConfig{Effort: Ptr(effort)},
		}
	}
	for _, shape := range []string{"string", "blocks"} {
		for _, leading := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/leading=%d", shape, leading), func(t *testing.T) {
				content := &ResponsesMessageContent{ContentStr: Ptr(header)}
				if shape == "blocks" {
					content = &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{Type: ResponsesInputMessageContentBlockTypeText, Text: Ptr(header)}}}
				}
				var input []ResponsesMessage
				for range leading {
					input = append(input, effortOnly("high"))
				}
				input = append(input,
					ResponsesMessage{Role: Ptr(ResponsesInputMessageRoleSystem), Content: content},
					ResponsesMessage{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr("alpha")}},
				)
				original := slices.Clone(input)
				r := &BifrostResponsesRequest{Input: input}
				before, err := MarshalSorted(r)
				require.NoError(t, err)

				r.ExtractAnthropicBillingHeader()
				require.Len(t, r.Input, leading+1)
				for i := range leading {
					assert.True(t, r.Input[i].IsEffortOnlySystemItem(), "item %d", i)
				}
				assert.Equal(t, "alpha", *r.Input[leading].Content.ContentStr)
				normalized, err := MarshalSorted(r)
				require.NoError(t, err)
				assert.NotContains(t, string(normalized), "x-anthropic-billing-header:")
				// Removal must not shift items in the caller's backing array.
				assert.Equal(t, original, input)

				restored := r.WithAnthropicBillingHeader()
				after, err := MarshalSorted(restored)
				require.NoError(t, err)
				assert.Equal(t, string(before), string(after))
			})
		}
	}
	t.Run("effort-only items alone", func(t *testing.T) {
		r := &BifrostResponsesRequest{Input: []ResponsesMessage{effortOnly("low")}}
		r.ExtractAnthropicBillingHeader()
		assert.Nil(t, r.anthropicBillingHeader)
		require.Len(t, r.Input, 1)
	})
}

// TestPerMessageEffortInEffect pins Anthropic's position rules for per-message effort
// (https://platform.claude.com/docs/en/build-with-claude/effort-per-message), in the shapes
// Pi sends: a marker before every assistant turn plus a trailing one with the active level.
func TestPerMessageEffortInEffect(t *testing.T) {
	user := func(text string) ResponsesMessage {
		return ResponsesMessage{Type: Ptr(ResponsesMessageTypeMessage), Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr(text)}}
	}
	marker := func(effort string) ResponsesMessage {
		return ResponsesMessage{
			Type:         Ptr(ResponsesMessageTypeMessage),
			Role:         Ptr(ResponsesInputMessageRoleSystem),
			Content:      &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{}},
			OutputConfig: &ResponsesMessageOutputConfig{Effort: Ptr(effort)},
		}
	}
	assistant := ResponsesMessage{Type: Ptr(ResponsesMessageTypeMessage), Role: Ptr(ResponsesInputMessageRoleAssistant), Content: &ResponsesMessageContent{ContentStr: Ptr("ok")}}
	call := ResponsesMessage{Type: Ptr(ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &ResponsesToolMessage{CallID: Ptr("c1"), Name: Ptr("read")}}
	result := ResponsesMessage{Type: Ptr(ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &ResponsesToolMessage{CallID: Ptr("c1")}}
	reminder := ResponsesMessage{Type: Ptr(ResponsesMessageTypeMessage), Role: Ptr(ResponsesInputMessageRoleSystem), Content: &ResponsesMessageContent{ContentStr: Ptr("be terse")}}

	for _, tc := range []struct {
		name  string
		input []ResponsesMessage
		want  string
	}{
		{"no marker", []ResponsesMessage{user("hi")}, ""},
		{"trailing marker after a new user turn sets this reply", []ResponsesMessage{user("hi"), marker("xhigh")}, "xhigh"},
		{"leading marker applies from the first user turn", []ResponsesMessage{marker("low"), user("hi")}, "low"},
		{"marker after an assistant turn waits", []ResponsesMessage{user("hi"), assistant, marker("xhigh")}, ""},
		{"waiting marker applies at the next user turn", []ResponsesMessage{user("hi"), assistant, marker("xhigh"), user("again")}, "xhigh"},
		{"level holds across a tool loop", []ResponsesMessage{user("hi"), marker("high"), call, result, marker("high"), call, result}, "high"},
		{"change after a tool result waits for new input", []ResponsesMessage{user("hi"), marker("high"), call, result, marker("xhigh")}, "high"},
		{"tool result plus new text is new input", []ResponsesMessage{user("hi"), marker("high"), call, result, user("also tests"), marker("xhigh")}, "xhigh"},
		{"system text between user turn and marker is transparent", []ResponsesMessage{user("hi"), reminder, marker("max")}, "max"},
		{"later marker on the same turn wins", []ResponsesMessage{user("hi"), marker("low"), marker("medium")}, "medium"},
		{"text-bearing system message can carry the change", []ResponsesMessage{user("hi"), {Type: Ptr(ResponsesMessageTypeMessage), Role: Ptr(ResponsesInputMessageRoleDeveloper), Content: &ResponsesMessageContent{ContentStr: Ptr("r")}, OutputConfig: &ResponsesMessageOutputConfig{Effort: Ptr("low")}}}, "low"},
		{"empty user message is not new input", []ResponsesMessage{user("hi"), assistant, marker("xhigh"), {Type: Ptr(ResponsesMessageTypeMessage), Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr("")}}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, PerMessageEffortInEffect(tc.input))
		})
	}
}

// TestHoistPerMessageEffort covers the wire-neutral fallback every provider without per-message
// effort uses: the marker is dropped and the reply runs at the level in effect.
func TestHoistPerMessageEffort(t *testing.T) {
	newReq := func(reasoning *ResponsesParametersReasoning) *BifrostResponsesRequest {
		var input []ResponsesMessage
		require.NoError(t, json.Unmarshal([]byte(`[
			{"type":"message","role":"user","content":"Review this diff."},
			{"type":"message","role":"system","content":"reminder","output_config":{"effort":"medium"}},
			{"type":"message","role":"system","content":[],"output_config":{"effort":"xhigh"}}
		]`), &input))
		r := &BifrostResponsesRequest{Provider: OpenAI, Model: "m", Input: input}
		if reasoning != nil {
			r.Params = &ResponsesParameters{Reasoning: reasoning}
		}
		return r
	}

	t.Run("drops markers and sets the level in effect without touching the caller", func(t *testing.T) {
		r := newReq(&ResponsesParametersReasoning{Effort: Ptr("low"), Summary: Ptr("auto")})
		before, err := MarshalSorted(r)
		require.NoError(t, err)

		out := r.HoistPerMessageEffort()
		require.Len(t, out.Input, 2)
		assert.Nil(t, out.Input[1].OutputConfig, "text-bearing system item keeps its text, sheds the override")
		assert.Equal(t, "reminder", *out.Input[1].Content.ContentStr)
		assert.Equal(t, "xhigh", *out.Params.Reasoning.Effort)
		assert.Equal(t, "auto", *out.Params.Reasoning.Summary)

		after, err := MarshalSorted(r)
		require.NoError(t, err)
		assert.JSONEq(t, string(before), string(after), "caller's request was modified")
	})

	t.Run("creates reasoning when the request has none", func(t *testing.T) {
		out := newReq(nil).HoistPerMessageEffort()
		require.NotNil(t, out.Params)
		assert.Equal(t, "xhigh", *out.Params.Reasoning.Effort)
	})

	for _, off := range []*ResponsesParametersReasoning{{Effort: Ptr("none")}, {Type: Ptr("between_tools"), Effort: Ptr("high")}} {
		t.Run("thinking off keeps the request-level effort", func(t *testing.T) {
			r := newReq(off)
			out := r.HoistPerMessageEffort()
			require.Len(t, out.Input, 2)
			assert.Same(t, r.Params, out.Params)
		})
	}

	t.Run("no marker returns the request itself", func(t *testing.T) {
		r := &BifrostResponsesRequest{Input: []ResponsesMessage{{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr("hi")}}}}
		assert.Same(t, r, r.HoistPerMessageEffort())
		var nilReq *BifrostResponsesRequest
		assert.Nil(t, nilReq.HoistPerMessageEffort())
	})
}

func TestAnthropicBillingHeaderRestoresPositionsAndCacheMarkers(t *testing.T) {
	header := "x-anthropic-billing-header: cc_version=2.1.270.42c;"
	block := func(text string) ResponsesMessageContentBlock {
		return ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeText, Text: Ptr(text)}
	}
	for _, onlyHeaders := range []bool{false, true} {
		blocks := []ResponsesMessageContentBlock{block(header), block(header)}
		if !onlyHeaders {
			blocks = []ResponsesMessageContentBlock{block("first"), block(header), block("last"), block(header)}
		}
		blocks[1].CacheControl = &CacheControl{Type: CacheControlTypeEphemeral}
		r := &BifrostResponsesRequest{Input: []ResponsesMessage{
			{Role: Ptr(ResponsesInputMessageRoleSystem), Content: &ResponsesMessageContent{ContentBlocks: blocks}},
			{Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr("hello")}},
		}}
		before, err := MarshalSorted(r)
		require.NoError(t, err)
		r.ExtractAnthropicBillingHeader()
		normalized, err := MarshalSorted(r)
		require.NoError(t, err)
		assert.NotContains(t, string(normalized), "x-anthropic-billing-header:")
		// Core fallbacks shallow-copy the request; the private metadata must survive.
		fallback := *r
		restored := fallback.WithAnthropicBillingHeader()
		after, err := MarshalSorted(restored)
		require.NoError(t, err)
		assert.Equal(t, string(before), string(after))
		unchanged, err := MarshalSorted(r)
		require.NoError(t, err)
		assert.Equal(t, string(normalized), string(unchanged))
	}
}

// TestBifrostResponsesStreamResponseOmitsEmptyItem verifies that events without
// an item object (response.created, output_text.delta, response.completed, ...)
// do not serialize "item": null. Strict Responses API clients (e.g. opencode's
// open-responses protocol) reject events where "item" is present but null —
// the field only belongs on output_item.added / output_item.done.
func TestBifrostResponsesStreamResponseOmitsEmptyItem(t *testing.T) {
	for _, typ := range []ResponsesStreamResponseType{
		ResponsesStreamResponseTypeCreated,
		ResponsesStreamResponseTypeInProgress,
		ResponsesStreamResponseTypeOutputTextDelta,
		ResponsesStreamResponseTypeContentPartAdded,
		ResponsesStreamResponseTypeCompleted,
	} {
		ev := &BifrostResponsesStreamResponse{Type: typ, SequenceNumber: 0}
		encoded, err := MarshalSorted(ev)
		if err != nil {
			t.Fatalf("%s: marshal: %v", typ, err)
		}
		var decoded map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("%s: unmarshal encoded event: %v", typ, err)
		}
		if _, ok := decoded["item"]; ok {
			t.Errorf("%s: event without item serializes an item field:\n%s", typ, encoded)
		}
	}

	for _, typ := range []ResponsesStreamResponseType{
		ResponsesStreamResponseTypeOutputItemAdded,
		ResponsesStreamResponseTypeOutputItemDone,
	} {
		withItem := &BifrostResponsesStreamResponse{
			Type: typ,
			Item: &ResponsesMessage{Type: Ptr(ResponsesMessageTypeMessage), ID: Ptr("msg_1")},
		}
		encoded, err := MarshalSorted(withItem)
		if err != nil {
			t.Fatalf("%s: marshal: %v", typ, err)
		}
		var decoded map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("%s: unmarshal encoded event: %v", typ, err)
		}
		itemJSON, ok := decoded["item"]
		if !ok {
			t.Errorf("%s: lost item object:\n%s", typ, encoded)
			continue
		}
		var item ResponsesMessage
		if err := json.Unmarshal(itemJSON, &item); err != nil {
			t.Fatalf("%s: unmarshal item: %v", typ, err)
		}
		if item.ID == nil || *item.ID != "msg_1" {
			t.Errorf("%s: unexpected item payload: %#v", typ, item)
		}
	}
}

func TestBifrostResponsesStreamResponseLogProbsScopedToApplicableEvents(t *testing.T) {
	created := &BifrostResponsesStreamResponse{Type: ResponsesStreamResponseTypeCreated, SequenceNumber: 0}
	encoded, err := MarshalSorted(created)
	if err != nil {
		t.Fatalf("created: marshal: %v", err)
	}
	var createdDecoded map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &createdDecoded); err != nil {
		t.Fatalf("created: unmarshal encoded event: %v", err)
	}
	if _, ok := createdDecoded["logprobs"]; ok {
		t.Fatalf("created: unexpected logprobs field: %s", encoded)
	}

	delta := (&BifrostResponsesStreamResponse{Type: ResponsesStreamResponseTypeOutputTextDelta}).WithDefaults()
	encoded, err = MarshalSorted(delta)
	if err != nil {
		t.Fatalf("output_text.delta: marshal: %v", err)
	}
	var deltaDecoded map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &deltaDecoded); err != nil {
		t.Fatalf("output_text.delta: unmarshal encoded event: %v", err)
	}
	logprobsJSON, ok := deltaDecoded["logprobs"]
	if !ok {
		t.Fatalf("output_text.delta: missing logprobs field: %s", encoded)
	}
	var logprobs []ResponsesOutputMessageContentTextLogProb
	if err := json.Unmarshal(logprobsJSON, &logprobs); err != nil {
		t.Fatalf("output_text.delta: unmarshal logprobs: %v", err)
	}
	if logprobs == nil || len(logprobs) != 0 {
		t.Fatalf("output_text.delta: expected empty logprobs array, got %#v", logprobs)
	}
}

func TestBifrostResponsesStreamResponsePreservesOpenAIStreamMetadata(t *testing.T) {
	raw := []byte(`{"type":"response.reasoning_summary_text.delta","delta":"thinking","item_id":"rs_123","obfuscation":"opaque","output_index":0,"sequence_number":4,"summary_index":0}`)

	var resp BifrostResponsesStreamResponse
	if err := Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal response stream chunk: %v", err)
	}

	if resp.SummaryIndex == nil || *resp.SummaryIndex != 0 {
		t.Fatalf("expected summary_index to survive unmarshal, got %#v", resp.SummaryIndex)
	}
	if resp.Obfuscation == nil || *resp.Obfuscation != "opaque" {
		t.Fatalf("expected obfuscation to survive unmarshal, got %#v", resp.Obfuscation)
	}

	defaulted := resp.WithDefaults()
	if defaulted.SummaryIndex == nil || *defaulted.SummaryIndex != 0 {
		t.Fatalf("expected summary_index to survive WithDefaults, got %#v", defaulted.SummaryIndex)
	}
	if defaulted.Obfuscation == nil || *defaulted.Obfuscation != "opaque" {
		t.Fatalf("expected obfuscation to survive WithDefaults, got %#v", defaulted.Obfuscation)
	}

	encoded, err := MarshalSorted(defaulted)
	if err != nil {
		t.Fatalf("marshal defaulted response stream chunk: %v", err)
	}
	if !strings.Contains(string(encoded), `"summary_index":0`) {
		t.Fatalf("expected encoded chunk to contain summary_index, got %s", encoded)
	}
	if !strings.Contains(string(encoded), `"obfuscation":"opaque"`) {
		t.Fatalf("expected encoded chunk to contain obfuscation, got %s", encoded)
	}

	encodedChunk, err := MarshalSorted(BifrostStreamChunk{BifrostResponsesStreamResponse: defaulted})
	if err != nil {
		t.Fatalf("marshal response stream chunk wrapper: %v", err)
	}
	if !strings.Contains(string(encodedChunk), `"summary_index":0`) {
		t.Fatalf("expected encoded stream chunk to contain summary_index, got %s", encodedChunk)
	}
	if !strings.Contains(string(encodedChunk), `"obfuscation":"opaque"`) {
		t.Fatalf("expected encoded stream chunk to contain obfuscation, got %s", encodedChunk)
	}
}

// TestBifrostResponsesStreamResponseSignatureOnlyReasoningDeltaHasDelta covers the
// text-less reasoning_summary_text.delta Anthropic and Bedrock use to carry the thinking
// signature: the Responses spec requires a string delta on that event, and strict clients
// (openai-java: "`delta` is not set") abort the stream without it.
func TestBifrostResponsesStreamResponseSignatureOnlyReasoningDeltaHasDelta(t *testing.T) {
	signatureOnly := func() *BifrostResponsesStreamResponse {
		return &BifrostResponsesStreamResponse{
			Type:           ResponsesStreamResponseTypeReasoningSummaryTextDelta,
			SequenceNumber: 4,
			OutputIndex:    new(0),
			SummaryIndex:   new(0),
			ContentIndex:   new(0),
			ItemID:         new("rs_1"),
			Signature:      new("sig_abc"),
		}
	}
	for _, tc := range []struct {
		name   string
		encode func(*BifrostResponsesStreamResponse) ([]byte, error)
	}{
		{"sonic", func(r *BifrostResponsesStreamResponse) ([]byte, error) { return Marshal(r) }},
		{"sorted", func(r *BifrostResponsesStreamResponse) ([]byte, error) { return MarshalSorted(r) }},
		{"encoding/json", func(r *BifrostResponsesStreamResponse) ([]byte, error) { return json.Marshal(r) }},
		{"v1 responses chunk", func(r *BifrostResponsesStreamResponse) ([]byte, error) {
			return MarshalSorted(BifrostStreamChunk{BifrostResponsesStreamResponse: r})
		}},
		{"openai WithDefaults", func(r *BifrostResponsesStreamResponse) ([]byte, error) { return Marshal(r.WithDefaults()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := signatureOnly()
			encoded, err := tc.encode(ev)
			require.NoError(t, err)
			delta := gjson.GetBytes(encoded, "delta")
			assert.Equal(t, gjson.String, delta.Type, "delta must be a string: %s", encoded)
			assert.Equal(t, "", delta.Str)
			assert.Equal(t, "sig_abc", gjson.GetBytes(encoded, "signature").Str)
			assert.Nil(t, ev.Delta, "marshaling must not mutate the caller's event")
		})
	}

	t.Run("text delta unchanged", func(t *testing.T) {
		// Gemini sends text and signature on one delta.
		ev := signatureOnly()
		ev.Delta = new("thinking")
		encoded, err := MarshalSorted(ev)
		require.NoError(t, err)
		assert.Equal(t, "thinking", gjson.GetBytes(encoded, "delta").Str)
		assert.Equal(t, "sig_abc", gjson.GetBytes(encoded, "signature").Str)
	})

	t.Run("other events gain no delta", func(t *testing.T) {
		for _, typ := range []ResponsesStreamResponseType{
			ResponsesStreamResponseTypeReasoningSummaryTextDone,
			ResponsesStreamResponseTypeOutputItemAdded,
			ResponsesStreamResponseTypeCompleted,
		} {
			encoded, err := MarshalSorted(&BifrostResponsesStreamResponse{Type: typ})
			require.NoError(t, err)
			assert.False(t, gjson.GetBytes(encoded, "delta").Exists(), "%s: %s", typ, encoded)
		}
	})
}

// BenchmarkHoistPerMessageEffort measures the per-request cost the converters without per-message
// effort now pay: a scan with no allocation when no item carries OutputConfig (the common case),
// and one input copy when a client such as Pi sends markers.
func BenchmarkHoistPerMessageEffort(b *testing.B) {
	conversation := func(turns int, markers bool) *BifrostResponsesRequest {
		var input []ResponsesMessage
		for i := range turns {
			if markers {
				input = append(input, ResponsesMessage{Type: Ptr(ResponsesMessageTypeMessage), Role: Ptr(ResponsesInputMessageRoleSystem), Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{}}, OutputConfig: &ResponsesMessageOutputConfig{Effort: Ptr("high")}})
			}
			input = append(input,
				ResponsesMessage{Type: Ptr(ResponsesMessageTypeMessage), Role: Ptr(ResponsesInputMessageRoleAssistant), Content: &ResponsesMessageContent{ContentStr: Ptr(fmt.Sprintf("reply %d", i))}},
				ResponsesMessage{Type: Ptr(ResponsesMessageTypeMessage), Role: Ptr(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: Ptr(fmt.Sprintf("turn %d", i))}},
			)
		}
		return &BifrostResponsesRequest{Input: input, Params: &ResponsesParameters{Reasoning: &ResponsesParametersReasoning{Effort: Ptr("low")}}}
	}
	for _, tc := range []struct {
		name    string
		turns   int
		markers bool
	}{
		{"no_marker_200_items", 100, false},
		{"pi_markers_300_items", 100, true},
		{"no_marker_2000_items", 1000, false},
		{"pi_markers_3000_items", 1000, true},
	} {
		r := conversation(tc.turns, tc.markers)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = r.HoistPerMessageEffort()
			}
		})
	}
}

func BenchmarkBifrostResponsesStreamResponseMarshalReasoningDelta(b *testing.B) {
	for _, bc := range []struct {
		name string
		ev   *BifrostResponsesStreamResponse
	}{
		{"text", &BifrostResponsesStreamResponse{Type: ResponsesStreamResponseTypeReasoningSummaryTextDelta, OutputIndex: new(0), SummaryIndex: new(0), ItemID: new("rs_1"), Delta: new("thinking")}},
		{"signature_only", &BifrostResponsesStreamResponse{Type: ResponsesStreamResponseTypeReasoningSummaryTextDelta, OutputIndex: new(0), SummaryIndex: new(0), ItemID: new("rs_1"), Signature: new("sig_abc")}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			chunk := BifrostStreamChunk{BifrostResponsesStreamResponse: bc.ev}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := MarshalSorted(chunk); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestBifrostResponsesResponseWithDefaultsPreservesDeferredServiceTier(t *testing.T) {
	resp := &BifrostResponsesResponse{ServiceTier: Ptr(BifrostServiceTierDeferred)}
	assert.Equal(t, Ptr(BifrostServiceTierDeferred), resp.WithDefaults().ServiceTier)
}

func BenchmarkResponsesWithDefaultsServiceTier(b *testing.B) {
	for _, tier := range []BifrostServiceTier{BifrostServiceTierAuto, BifrostServiceTierDeferred} {
		b.Run(string(tier), func(b *testing.B) {
			resp := &BifrostResponsesResponse{ServiceTier: &tier}
			for b.Loop() {
				resp.WithDefaults()
			}
		})
	}
}

func TestBifrostResponsesResponseWithDefaultsPreservesUltrafastServiceTier(t *testing.T) {
	tier := BifrostServiceTierUltrafast
	got := (&BifrostResponsesResponse{ServiceTier: &tier}).WithDefaults()
	if got.ServiceTier == nil || *got.ServiceTier != BifrostServiceTierUltrafast {
		t.Fatalf("service tier = %v, want ultrafast", got.ServiceTier)
	}
}

// OpenAI echoes service_tier "fast" (the renamed Priority tier) on served
// requests; the client must see that value, not a coerced "auto".
func TestBifrostResponsesResponseWithDefaultsPreservesFastServiceTier(t *testing.T) {
	tier := BifrostServiceTierFast
	got := (&BifrostResponsesResponse{ServiceTier: &tier}).WithDefaults()
	if got.ServiceTier == nil || *got.ServiceTier != BifrostServiceTierFast {
		t.Fatalf("service tier = %v, want fast", got.ServiceTier)
	}
}

// WithDefaults shapes the wire copy. Governance prices the same response in a goroutine, so the
// advisor passes and the rest of the caller's usage must survive it.
func TestBifrostResponsesResponseWithDefaultsLeavesUsageUntouched(t *testing.T) {
	usage := &ResponsesResponseUsage{
		Type:         Ptr("message"),
		InputTokens:  10,
		OutputTokens: 1,
		Iterations:   []ResponsesResponseUsage{{Type: Ptr("advisor_message"), Model: Ptr("claude-opus-4-8"), InputTokens: 2000}},
	}
	got := (&BifrostResponsesResponse{Usage: usage}).WithDefaults()

	if got.Usage.Iterations != nil || got.Usage.Type != nil || got.Usage.InputTokensDetails == nil || got.Usage.OutputTokensDetails == nil {
		t.Fatalf("wire usage = %+v, want iterations and type cleared and token details defaulted", got.Usage)
	}
	if got.Usage.InputTokens != 10 || got.Usage.OutputTokens != 1 {
		t.Fatalf("wire usage tokens = %d/%d, want 10/1", got.Usage.InputTokens, got.Usage.OutputTokens)
	}
	if len(usage.Iterations) != 1 || usage.Type == nil || usage.InputTokensDetails != nil || usage.OutputTokensDetails != nil {
		t.Fatalf("WithDefaults changed the caller's usage: %+v", usage)
	}
}

// Cursor (and other Chat Completions clients) send function tools nested under
// a "function" wrapper. The unmarshal must lift name/description/parameters so
// providers that require a top-level name (e.g. Bedrock) don't reject the tool.
func TestResponsesToolUnmarshalLiftsChatCompletionsFunctionWrapper(t *testing.T) {
	raw := []byte(`{
		"type": "function",
		"function": {
			"name": "read_file",
			"description": "Reads a file",
			"parameters": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]},
			"strict": true
		}
	}`)

	var tool ResponsesTool
	if err := Unmarshal(raw, &tool); err != nil {
		t.Fatalf("unmarshal chat-completions-format tool: %v", err)
	}

	if tool.Name == nil || *tool.Name != "read_file" {
		t.Fatalf("expected name lifted from function wrapper, got %#v", tool.Name)
	}
	if tool.Description == nil || *tool.Description != "Reads a file" {
		t.Fatalf("expected description lifted from function wrapper, got %#v", tool.Description)
	}
	if tool.ResponsesToolFunction == nil || tool.ResponsesToolFunction.Parameters == nil {
		t.Fatalf("expected parameters lifted from function wrapper, got %#v", tool.ResponsesToolFunction)
	}
	if len(tool.ResponsesToolFunction.Parameters.Required) != 1 || tool.ResponsesToolFunction.Parameters.Required[0] != "path" {
		t.Fatalf("expected parameters schema to survive, got %#v", tool.ResponsesToolFunction.Parameters)
	}
	if tool.ResponsesToolFunction.Strict == nil || !*tool.ResponsesToolFunction.Strict {
		t.Fatalf("expected strict lifted from function wrapper, got %#v", tool.ResponsesToolFunction.Strict)
	}
}

func TestResponsesToolUnmarshalTopLevelFieldsWinOverFunctionWrapper(t *testing.T) {
	tests := []struct {
		name            string
		raw             string
		wantName        string
		wantDescription string
		wantStrict      *bool
		wantParamKey    string
	}{
		{
			name: "name_and_parameters",
			raw: `{
				"type": "function",
				"name": "top_level_name",
				"parameters": {"type": "object", "properties": {"a": {"type": "string"}}},
				"function": {
					"name": "nested_name",
					"parameters": {"type": "object", "properties": {"b": {"type": "string"}}}
				}
			}`,
			wantName:     "top_level_name",
			wantParamKey: "a",
		},
		{
			name: "description",
			raw: `{
				"type": "function",
				"name": "top_level_name",
				"description": "top-level description",
				"function": {"name": "nested_name", "description": "nested description"}
			}`,
			wantName:        "top_level_name",
			wantDescription: "top-level description",
		},
		{
			name: "explicit_strict_false",
			raw: `{
				"type": "function",
				"strict": false,
				"function": {"name": "nested_name", "strict": true}
			}`,
			// Name is still lifted from the wrapper; the explicit top-level
			// strict:false must not be overwritten by the nested strict:true.
			wantName:   "nested_name",
			wantStrict: Ptr(false),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tool ResponsesTool
			if err := Unmarshal([]byte(tt.raw), &tool); err != nil {
				t.Fatalf("unmarshal mixed-format tool: %v", err)
			}

			if tool.Name == nil || *tool.Name != tt.wantName {
				t.Fatalf("expected name %q, got %#v", tt.wantName, tool.Name)
			}
			if tool.ResponsesToolFunction == nil {
				t.Fatalf("expected function tool payload, got nil")
			}
			if tt.wantDescription != "" && (tool.Description == nil || *tool.Description != tt.wantDescription) {
				t.Fatalf("expected description %q, got %#v", tt.wantDescription, tool.Description)
			}
			if tt.wantStrict != nil {
				if tool.ResponsesToolFunction.Strict == nil || *tool.ResponsesToolFunction.Strict != *tt.wantStrict {
					t.Fatalf("expected strict %v, got %#v", *tt.wantStrict, tool.ResponsesToolFunction.Strict)
				}
			}
			if tt.wantParamKey != "" {
				if tool.ResponsesToolFunction.Parameters == nil || tool.ResponsesToolFunction.Parameters.Properties == nil {
					t.Fatalf("expected parameters present, got %#v", tool.ResponsesToolFunction)
				}
				if _, ok := tool.ResponsesToolFunction.Parameters.Properties.Get(tt.wantParamKey); !ok {
					t.Fatalf("expected top-level parameters to win, got %#v", tool.ResponsesToolFunction.Parameters)
				}
			}
		})
	}
}

func TestResponsesToolUnmarshalRejectsMalformedFunctionWrapper(t *testing.T) {
	raw := []byte(`{"type": "function", "function": "not_an_object"}`)

	var tool ResponsesTool
	err := Unmarshal(raw, &tool)
	if err == nil {
		t.Fatalf("expected error for malformed function wrapper, got nil")
	}
	if !strings.Contains(err.Error(), "invalid 'function' object") {
		t.Fatalf("expected contextual error, got %v", err)
	}
}

func TestBifrostResponsesResponseUnmarshalTimestamps(t *testing.T) {
	t.Run("float created_at is truncated to int", func(t *testing.T) {
		raw := []byte(`{"object":"response","model":"m","created_at":1716000000.5,"output":[]}`)
		var r BifrostResponsesResponse
		if err := Unmarshal(raw, &r); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if r.CreatedAt != 1716000000 {
			t.Fatalf("expected CreatedAt 1716000000, got %d", r.CreatedAt)
		}
		if r.CompletedAt != nil {
			t.Fatalf("expected CompletedAt nil, got %v", r.CompletedAt)
		}
	})

	t.Run("integer created_at is preserved", func(t *testing.T) {
		raw := []byte(`{"object":"response","model":"m","created_at":1716000000,"output":[]}`)
		var r BifrostResponsesResponse
		if err := Unmarshal(raw, &r); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if r.CreatedAt != 1716000000 {
			t.Fatalf("expected CreatedAt 1716000000, got %d", r.CreatedAt)
		}
	})

	t.Run("null completed_at leaves field nil", func(t *testing.T) {
		raw := []byte(`{"object":"response","model":"m","created_at":1716000000,"completed_at":null,"output":[]}`)
		var r BifrostResponsesResponse
		if err := Unmarshal(raw, &r); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if r.CompletedAt != nil {
			t.Fatalf("expected CompletedAt nil, got %v", r.CompletedAt)
		}
	})

	t.Run("absent completed_at leaves field nil", func(t *testing.T) {
		raw := []byte(`{"object":"response","model":"m","created_at":1716000000,"output":[]}`)
		var r BifrostResponsesResponse
		if err := Unmarshal(raw, &r); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if r.CompletedAt != nil {
			t.Fatalf("expected CompletedAt nil, got %v", r.CompletedAt)
		}
	})

	t.Run("float completed_at is truncated to int", func(t *testing.T) {
		raw := []byte(`{"object":"response","model":"m","created_at":1716000000,"completed_at":1716000099.9,"output":[]}`)
		var r BifrostResponsesResponse
		if err := Unmarshal(raw, &r); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if r.CompletedAt == nil || *r.CompletedAt != 1716000099 {
			t.Fatalf("expected CompletedAt 1716000099, got %v", r.CompletedAt)
		}
	})
}

func TestResponsesMessageContentUnmarshalJSONBoundaries(t *testing.T) {
	tests := []struct {
		name string
		data string
		want ResponsesMessageContent
	}{
		{name: "empty string", data: `""`, want: ResponsesMessageContent{ContentStr: Ptr("")}},
		{name: "string with whitespace", data: " \t\r\n\"hello\" \t\r\n", want: ResponsesMessageContent{ContentStr: Ptr("hello")}},
		{name: "escaped string", data: `"line\n\"quote\"\u4e16\u754c"`, want: ResponsesMessageContent{ContentStr: Ptr("line\n\"quote\"\u4e16\u754c")}},
		{name: "null", data: " \t\r\nnull \t\r\n", want: ResponsesMessageContent{ContentStr: Ptr("")}},
		{name: "empty array", data: " \t\r\n[] \t\r\n", want: ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{}}},
		{
			name: "content blocks",
			data: `[{"type":"input_text","text":"hello"}]`,
			want: ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
				{Type: ResponsesInputMessageContentBlockTypeText, Text: Ptr("hello")},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got ResponsesMessageContent
			require.NoError(t, got.UnmarshalJSON([]byte(tt.data)))
			assert.Equal(t, tt.want, got)
		})
	}

	invalid := []struct {
		name string
		data string
	}{
		{name: "empty", data: ""},
		{name: "whitespace only", data: " \t\r\n"},
		{name: "object", data: `{}`},
		{name: "number", data: `123`},
		{name: "boolean", data: `true`},
		{name: "non JSON whitespace", data: "\vnull"},
		{name: "truncated null", data: `nul`},
		{name: "truncated string", data: `"unterminated`},
		{name: "invalid escape", data: `"\q"`},
		{name: "truncated array", data: `[`},
		{name: "invalid array item", data: `[{"type":"input_text","text":"new"},42]`},
		{name: "trailing comma", data: `[{},]`},
		{name: "trailing value", data: `"text" false`},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			before := ResponsesMessageContent{ContentStr: Ptr("previous")}
			got := before
			err := got.UnmarshalJSON([]byte(tt.data))
			const wantError = "content field is neither a string nor an array of Content blocks"
			require.EqualError(t, err, wantError)
			assert.Equal(t, before, got, "failed decode changed receiver")
		})
	}
}

// TestResponsesMessageContentEmptyMarshalsToEmptyString verifies that empty
// content serializes as "" rather than null, since the OpenAI Responses API
// rejects null content.
func TestResponsesMessageContentEmptyMarshalsToEmptyString(t *testing.T) {
	encoded, err := MarshalSorted(ResponsesMessageContent{})
	if err != nil {
		t.Fatalf("marshal empty content: %v", err)
	}
	if string(encoded) != `""` {
		t.Fatalf("expected empty content to marshal to \"\", got %s", encoded)
	}

	str := "hello"
	encodedStr, err := MarshalSorted(ResponsesMessageContent{ContentStr: &str})
	if err != nil {
		t.Fatalf("marshal string content: %v", err)
	}
	if string(encodedStr) != `"hello"` {
		t.Fatalf("expected string content to round-trip, got %s", encodedStr)
	}

	role := ResponsesInputMessageRoleUser
	msg := ResponsesMessage{Role: &role, Content: &ResponsesMessageContent{}}
	encodedMsg, err := MarshalSorted(msg)
	if err != nil {
		t.Fatalf("marshal message with empty content: %v", err)
	}
	if strings.Contains(string(encodedMsg), `"content":null`) {
		t.Fatalf("expected no null content in message, got %s", encodedMsg)
	}
	if !strings.Contains(string(encodedMsg), `"content":""`) {
		t.Fatalf("expected empty-string content in message, got %s", encodedMsg)
	}
}

// TestResponsesMessageToolCallArguments verifies that function/tool-call
// `arguments` parse whether the provider serializes them as a JSON string
// (`function_call` items) or as a JSON object (`tool_search_call` items, emitted
// when the request enables OpenAI's `tool_search` tool — captured live from
// api.openai.com). The object form previously failed with "Mismatch type string
// with value object", silently dropping the item mid-stream and hanging the
// client.
func TestResponsesMessageToolCallArguments(t *testing.T) {
	t.Run("string arguments are preserved", func(t *testing.T) {
		raw := []byte(`{"id":"fc_1","type":"function_call","status":"completed","name":"grafana","call_id":"call_123","arguments":"{\"query\":\"observability\"}"}`)

		var msg ResponsesMessage
		if err := Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal function_call item: %v", err)
		}
		if msg.ResponsesToolMessage == nil || msg.Arguments == nil {
			t.Fatalf("expected arguments to be set, got %#v", msg.ResponsesToolMessage)
		}
		if *msg.Arguments != `{"query":"observability"}` {
			t.Fatalf("expected stringified arguments, got %q", *msg.Arguments)
		}
		if msg.CallID == nil || *msg.CallID != "call_123" {
			t.Fatalf("expected call_id to survive, got %#v", msg.CallID)
		}
		if msg.Name == nil || *msg.Name != "grafana" {
			t.Fatalf("expected name to survive, got %#v", msg.Name)
		}
	})

	t.Run("object arguments are normalized to stringified json", func(t *testing.T) {
		raw := []byte(`{"id":"fc_1","type":"function_call","status":"completed","name":"grafana","call_id":"call_123","arguments":{"query":"observability"}}`)

		var msg ResponsesMessage
		if err := Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal function_call item with object arguments: %v", err)
		}
		if msg.ResponsesToolMessage == nil || msg.Arguments == nil {
			t.Fatalf("expected arguments to be set, got %#v", msg.ResponsesToolMessage)
		}
		if *msg.Arguments != `{"query":"observability"}` {
			t.Fatalf("expected object arguments to normalize to stringified json, got %q", *msg.Arguments)
		}
		if msg.CallID == nil || *msg.CallID != "call_123" {
			t.Fatalf("expected call_id to survive object-argument decode, got %#v", msg.CallID)
		}

		encoded, err := MarshalSorted(msg)
		if err != nil {
			t.Fatalf("marshal normalized message: %v", err)
		}
		if !strings.Contains(string(encoded), `"arguments":"{\"query\":\"observability\"}"`) {
			t.Fatalf("expected arguments to round-trip as a string, got %s", encoded)
		}
	})

	t.Run("empty object arguments", func(t *testing.T) {
		raw := []byte(`{"id":"fc_1","type":"function_call","name":"grafana","call_id":"call_123","arguments":{}}`)

		var msg ResponsesMessage
		if err := Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal function_call item with empty object arguments: %v", err)
		}
		if msg.Arguments == nil || *msg.Arguments != `{}` {
			t.Fatalf("expected empty object arguments to normalize to %q, got %#v", `{}`, msg.Arguments)
		}
	})

	t.Run("object arguments inside a streamed output_item.done event", func(t *testing.T) {
		raw := []byte(`{"type":"response.output_item.done","sequence_number":7,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","name":"grafana","call_id":"call_123","arguments":{"query":"observability"}}}`)

		var resp BifrostResponsesStreamResponse
		if err := Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal output_item.done with object arguments: %v", err)
		}
		if resp.Item == nil || resp.Item.ResponsesToolMessage == nil || resp.Item.Arguments == nil {
			t.Fatalf("expected streamed item arguments to be set, got %#v", resp.Item)
		}
		if *resp.Item.Arguments != `{"query":"observability"}` {
			t.Fatalf("expected streamed object arguments to normalize, got %q", *resp.Item.Arguments)
		}
	})

	// Real tool_search_call frames captured from api.openai.com by replaying
	// Codex's request (which enables the `tool_search` tool). These are the exact
	// frames that triggered the production "Mismatch type string with value
	// object" failure. tool_search items are preserved verbatim (see
	// rawPreserved), so the item must decode without error and re-encode
	// byte-identically, object-form arguments included.
	t.Run("real tool_search_call frames from openai", func(t *testing.T) {
		items := map[string]string{
			"in_progress (empty object)":   `{"id":"tsc_01429bcd111d3db1016a3abc8e12948191a9efb0edcbd7f68a","type":"tool_search_call","status":"in_progress","arguments":{},"call_id":"call_OYgDGFxcFL8POxRYssDHUsaM","execution":"client"}`,
			"completed (populated object)": `{"id":"tsc_01429bcd111d3db1016a3abc8e12948191a9efb0edcbd7f68a","type":"tool_search_call","status":"completed","arguments":{"query":"observability_repro sentry grafana websocket responses","limit":10},"call_id":"call_OYgDGFxcFL8POxRYssDHUsaM","execution":"client"}`,
		}
		events := map[string]string{
			"in_progress (empty object)":   `{"type":"response.output_item.added","output_index":1,"sequence_number":4,"item":` + items["in_progress (empty object)"] + `}`,
			"completed (populated object)": `{"type":"response.output_item.done","output_index":1,"sequence_number":5,"item":` + items["completed (populated object)"] + `}`,
		}
		for name, raw := range events {
			var resp BifrostResponsesStreamResponse
			if err := Unmarshal([]byte(raw), &resp); err != nil {
				t.Fatalf("[%s] unmarshal tool_search_call frame: %v", name, err)
			}
			if resp.Item == nil || resp.Item.Type == nil || *resp.Item.Type != ResponsesMessageTypeToolSearchCall {
				t.Fatalf("[%s] expected tool_search_call item, got %#v", name, resp.Item)
			}
			encoded, err := MarshalSorted(resp.Item)
			if err != nil {
				t.Fatalf("[%s] marshal preserved tool_search_call item: %v", name, err)
			}
			if string(encoded) != items[name] {
				t.Fatalf("[%s] expected item to round-trip verbatim\nwant: %s\ngot:  %s", name, items[name], encoded)
			}
		}
	})
}

func TestResponsesMessageMarshalsToolSearchArgumentsAsObject(t *testing.T) {
	toolSearchType := ResponsesMessageTypeToolSearchCall
	functionType := ResponsesMessageTypeFunctionCall
	callID := "call_123"

	t.Run("tool_search_call arguments marshal as a JSON object", func(t *testing.T) {
		args := `{"query":"observability logs","limit":10}`
		msg := ResponsesMessage{
			Type:                 &toolSearchType,
			ResponsesToolMessage: &ResponsesToolMessage{CallID: &callID, Arguments: &args},
		}
		encoded, err := MarshalSorted(msg)
		if err != nil {
			t.Fatalf("marshal tool_search_call: %v", err)
		}
		if !strings.Contains(string(encoded), `"arguments":{"query":"observability logs","limit":10}`) {
			t.Fatalf("expected object-valued arguments, got %s", encoded)
		}
		if strings.Contains(string(encoded), `"arguments":"`) {
			t.Fatalf("tool_search_call arguments must not be stringified, got %s", encoded)
		}
	})

	t.Run("tool_search_call empty arguments marshal as an empty object", func(t *testing.T) {
		args := `{}`
		msg := ResponsesMessage{
			Type:                 &toolSearchType,
			ResponsesToolMessage: &ResponsesToolMessage{CallID: &callID, Arguments: &args},
		}
		encoded, err := MarshalSorted(msg)
		if err != nil {
			t.Fatalf("marshal tool_search_call: %v", err)
		}
		if !strings.Contains(string(encoded), `"arguments":{}`) {
			t.Fatalf("expected empty object arguments, got %s", encoded)
		}
	})

	t.Run("function_call arguments stay a JSON string", func(t *testing.T) {
		args := `{"city":"Paris"}`
		msg := ResponsesMessage{
			Type:                 &functionType,
			ResponsesToolMessage: &ResponsesToolMessage{CallID: &callID, Arguments: &args},
		}
		encoded, err := MarshalSorted(msg)
		if err != nil {
			t.Fatalf("marshal function_call: %v", err)
		}
		if !strings.Contains(string(encoded), `"arguments":"{\"city\":\"Paris\"}"`) {
			t.Fatalf("expected stringified arguments, got %s", encoded)
		}
	})

	t.Run("real tool_search_call frame round-trips object -> string -> object", func(t *testing.T) {
		raw := []byte(`{"type":"response.output_item.done","output_index":1,"sequence_number":5,"item":{"id":"tsc_1","type":"tool_search_call","status":"completed","arguments":{"query":"observability logs","limit":10},"call_id":"call_1","execution":"client"}}`)

		var resp BifrostResponsesStreamResponse
		if err := Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal tool_search_call frame: %v", err)
		}
		if resp.Item == nil || resp.Item.Arguments == nil {
			t.Fatalf("expected parsed item arguments, got %#v", resp.Item)
		}
		if *resp.Item.Arguments != `{"query":"observability logs","limit":10}` {
			t.Fatalf("expected stringified internal arguments, got %q", *resp.Item.Arguments)
		}

		encoded, err := MarshalSorted(resp.Item)
		if err != nil {
			t.Fatalf("marshal parsed item: %v", err)
		}
		if !strings.Contains(string(encoded), `"arguments":{"query":"observability logs","limit":10}`) {
			t.Fatalf("expected re-emitted object arguments, got %s", encoded)
		}
		if strings.Contains(string(encoded), `"arguments":"`) {
			t.Fatalf("tool_search_call arguments must round-trip as an object, got %s", encoded)
		}
	})

	t.Run("non-tool item without arguments marshals without panicking", func(t *testing.T) {
		reasoningType := ResponsesMessageTypeReasoning
		msg := ResponsesMessage{Type: &reasoningType}
		encoded, err := MarshalSorted(msg)
		if err != nil {
			t.Fatalf("marshal reasoning item: %v", err)
		}
		if strings.Contains(string(encoded), `"arguments"`) {
			t.Fatalf("did not expect arguments key, got %s", encoded)
		}
	})
}

func TestResponsesMessagePreservesToolSearchExecution(t *testing.T) {
	raw := []byte(`{"id":"tsc_1","type":"tool_search_call","status":"completed","arguments":{"query":"loki"},"call_id":"call_1","execution":"client"}`)

	var msg ResponsesMessage
	if err := Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal tool_search_call: %v", err)
	}
	if msg.ResponsesToolMessage == nil || msg.Execution == nil || *msg.Execution != "client" {
		t.Fatalf("expected execution=client to survive unmarshal, got %#v", msg.ResponsesToolMessage)
	}

	encoded, err := MarshalSorted(msg)
	if err != nil {
		t.Fatalf("marshal tool_search_call: %v", err)
	}
	if !strings.Contains(string(encoded), `"execution":"client"`) {
		t.Fatalf("expected execution to round-trip, got %s", encoded)
	}
}

// A verbatim tool_search item surfaces its id, call_id and status, so converters can
// pair a call with its output and give rebuilt blocks a stable id, while the bytes
// still round-trip unchanged.
func TestResponsesMessageSurfacesToolSearchIdentity(t *testing.T) {
	raw := `{"id":"tsc_1","type":"tool_search_call","status":"completed","arguments":{"query":"loki"},"call_id":"call_1","execution":"client"}`
	var msg ResponsesMessage
	require.NoError(t, Unmarshal([]byte(raw), &msg))
	require.NotNil(t, msg.ID)
	assert.Equal(t, "tsc_1", *msg.ID)
	require.NotNil(t, msg.Status)
	assert.Equal(t, "completed", *msg.Status)
	require.NotNil(t, msg.ResponsesToolMessage)
	require.NotNil(t, msg.CallID)
	assert.Equal(t, "call_1", *msg.CallID)
	require.NotNil(t, msg.Arguments)
	assert.True(t, msg.IsVerbatimItem())
	assert.True(t, msg.IsClientToolSearchItem())
	encoded, err := MarshalSorted(msg)
	require.NoError(t, err)
	assert.Equal(t, raw, string(encoded))

	// Hosted search sends call_id null: no CallID, no client execution.
	var hosted ResponsesMessage
	require.NoError(t, Unmarshal([]byte(`{"id":"tsc_2","type":"tool_search_call","execution":"server","call_id":null,"arguments":{}}`), &hosted))
	assert.Equal(t, "tsc_2", *hosted.ID)
	assert.Nil(t, hosted.CallID)
	assert.False(t, hosted.IsClientToolSearchItem())
}

// A Gemini tool search item carries the signature Google issued as encrypted_content. A client
// replaying it sends the item back verbatim, so the verbatim decode must surface the signature
// for the Gemini converter to send back, and the bytes must still round-trip unchanged. An item
// Bifrost builds with only a signature must not gain a null reasoning summary.
func TestResponsesMessageSurfacesToolSearchSignature(t *testing.T) {
	for _, raw := range []string{
		`{"type":"tool_search_call","id":"ts_1","call_id":"ts_1","execution":"server","status":"completed","arguments":{"function_names":["f"]},"encrypted_content":"sig_call"}`,
		`{"type":"tool_search_output","call_id":"ts_1","execution":"server","status":"completed","tools":[{"type":"function","name":"f"}],"encrypted_content":"sig_result"}`,
	} {
		var msg ResponsesMessage
		require.NoError(t, Unmarshal([]byte(raw), &msg))
		require.NotNil(t, msg.ResponsesReasoning, raw)
		assert.Equal(t, gjson.Get(raw, "encrypted_content").String(), *msg.ResponsesReasoning.EncryptedContent)
		encoded, err := MarshalSorted(msg)
		require.NoError(t, err)
		assert.Equal(t, raw, string(encoded))
	}

	var plain ResponsesMessage
	require.NoError(t, Unmarshal([]byte(`{"type":"tool_search_call","id":"tsc_1","execution":"server","arguments":{}}`), &plain))
	assert.Nil(t, plain.ResponsesReasoning, "an item without a signature gains no reasoning")

	built := ResponsesMessage{
		Type:                  Ptr(ResponsesMessageTypeToolSearchOutput),
		ToolSearchOutputTools: json.RawMessage(`[{"type":"function","name":"f"}]`),
		ResponsesToolMessage:  &ResponsesToolMessage{CallID: Ptr("ts_1"), Execution: Ptr("server")},
		ResponsesReasoning:    &ResponsesReasoning{EncryptedContent: Ptr("sig")},
	}
	encoded, err := MarshalSorted(built)
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(encoded, "summary").Exists(), string(encoded))
	assert.Equal(t, "sig", gjson.GetBytes(encoded, "encrypted_content").String())
}

// An Anthropic tool_search_call replayed through /v1/responses (Bifrost's own output
// echoed back) surfaces its name and tool_references, so the Anthropic rebuild keeps
// the search variant and the discovered tools; the bytes still round-trip unchanged.
func TestResponsesMessageSurfacesAnthropicToolSearchReplay(t *testing.T) {
	raw := `{"id":"srvtoolu_bdrk_01","arguments":{"query":"summarize_source_1"},"call_id":"srvtoolu_bdrk_01","status":"completed","type":"tool_search_call","name":"tool_search_tool_bm25","tool_references":["summarize_source_1"]}`
	var msg ResponsesMessage
	require.NoError(t, Unmarshal([]byte(raw), &msg))
	require.NotNil(t, msg.ResponsesToolMessage)
	require.NotNil(t, msg.CallID)
	assert.Equal(t, "srvtoolu_bdrk_01", *msg.CallID)
	require.NotNil(t, msg.Name)
	assert.Equal(t, "tool_search_tool_bm25", *msg.Name)
	require.NotNil(t, msg.ResponsesToolSearchCall)
	assert.Equal(t, []string{"summarize_source_1"}, msg.ResponsesToolSearchCall.ToolReferences)
	require.NotNil(t, msg.Arguments)
	assert.JSONEq(t, `{"query":"summarize_source_1"}`, *msg.Arguments)
	assert.False(t, msg.IsClientToolSearchItem())
	encoded, err := MarshalSorted(msg)
	require.NoError(t, err)
	assert.Equal(t, raw, string(encoded))

	// OpenAI items carry neither field.
	var openai ResponsesMessage
	require.NoError(t, Unmarshal([]byte(`{"id":"tsc_1","type":"tool_search_call","status":"completed","arguments":{},"call_id":"call_1","execution":"client"}`), &openai))
	assert.Nil(t, openai.Name)
	assert.Nil(t, openai.ResponsesToolSearchCall)
}

func TestResponsesMessageToolSearchOutputToolNames(t *testing.T) {
	var msg ResponsesMessage
	require.NoError(t, Unmarshal([]byte(`{"type":"tool_search_output","tools":[{"type":"function","name":"get_weather"},{"type":"namespace","name":"crm","tools":[{"type":"function","name":"list_orders"},{"type":"function","name":"get_order"}]}]}`), &msg))
	assert.Equal(t, []string{"get_weather", "list_orders", "get_order"}, msg.ToolSearchOutputToolNames())
	assert.Nil(t, (&ResponsesMessage{}).ToolSearchOutputToolNames())
}

func TestClientToolSearchFunctionName(t *testing.T) {
	function := func(name string, deferred bool) ResponsesTool {
		tool := ResponsesTool{Type: ResponsesToolTypeFunction, Name: Ptr(name), ResponsesToolFunction: &ResponsesToolFunction{}}
		if deferred {
			tool.DeferLoading = Ptr(true)
		}
		return tool
	}
	withDeferLoading := func(tool ResponsesTool, deferred bool) ResponsesTool {
		tool.DeferLoading = Ptr(deferred)
		return tool
	}
	namespace := func(deferLoading *bool, members ...ResponsesTool) ResponsesTool {
		return ResponsesTool{Type: ResponsesToolTypeNamespace, Name: Ptr("mcp__demo"), DeferLoading: deferLoading,
			ResponsesToolNamespace: &ResponsesToolNamespace{Tools: members}}
	}
	defaultNamespace := func(deferLoading *bool, members ...ResponsesTool) ResponsesTool {
		return ResponsesTool{Type: ResponsesToolTypeNamespace, Name: Ptr("functions"), DeferLoading: deferLoading, ResponsesToolNamespace: &ResponsesToolNamespace{Tools: members}}
	}
	referenceHistory := []ResponsesMessage{
		{Type: Ptr(ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &ResponsesToolMessage{CallID: Ptr("c1"), Name: Ptr("find_tools")}},
		{Type: Ptr(ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &ResponsesToolMessage{CallID: Ptr("c1"), Output: &ResponsesToolMessageOutputStruct{
			ResponsesFunctionToolCallOutputBlocks: []ResponsesMessageContentBlock{{Type: ResponsesInputMessageContentBlockTypeToolReference, ToolName: Ptr("get_weather")}},
		}}},
	}
	for _, tc := range []struct {
		name  string
		tools []ResponsesTool
		input []ResponsesMessage
		want  string
	}{
		{"claude code name", []ResponsesTool{function("ToolSearch", false), function("get_weather", true)}, nil, "ToolSearch"},
		{"docs name", []ResponsesTool{function("tool_search", false), function("get_weather", true)}, nil, "tool_search"},
		{"history signal", []ResponsesTool{function("find_tools", false), function("get_weather", true)}, referenceHistory, "find_tools"},
		{"nothing deferred", []ResponsesTool{function("tool_search", false), function("get_weather", false)}, nil, ""},
		{"deferred search name is not the search", []ResponsesTool{function("tool_search", true)}, nil, ""},
		{"no search function", []ResponsesTool{function("lookup", false), function("get_weather", true)}, nil, ""},
		// Deferral inside a namespace counts the same way: the member's own defer_loading
		// when set, otherwise the namespace's.
		{"deferred namespace", []ResponsesTool{function("ToolSearch", false), namespace(Ptr(true), function("get_weather", false))}, nil, "ToolSearch"},
		{"deferred member of an eager namespace", []ResponsesTool{function("ToolSearch", false), namespace(nil, function("get_weather", true))}, nil, "ToolSearch"},
		// The default namespace is the top level under another spelling (Codex and
		// UnwrapDefaultNamespaceTools treat functions.ToolSearch and ToolSearch alike).
		{"search in the default namespace", []ResponsesTool{defaultNamespace(nil, function("ToolSearch", false)), namespace(Ptr(true), function("get_weather", false))}, nil, "ToolSearch"},
		{"deferred search in the default namespace is not the search", []ResponsesTool{defaultNamespace(nil, function("ToolSearch", true)), namespace(Ptr(true), function("get_weather", false))}, nil, ""},
		{"eager member of a deferred namespace", []ResponsesTool{function("ToolSearch", false), namespace(Ptr(true), withDeferLoading(function("get_weather", false), false))}, nil, ""},
		// A default-namespace member inherits the namespace's defer_loading like any other.
		{"search inheriting deferral from the default namespace is not the search", []ResponsesTool{defaultNamespace(Ptr(true), function("ToolSearch", false)), namespace(Ptr(true), function("get_weather", false))}, nil, ""},
		{"eager search in a deferred default namespace", []ResponsesTool{defaultNamespace(Ptr(true), withDeferLoading(function("ToolSearch", false), false)), namespace(Ptr(true), function("get_weather", false))}, nil, "ToolSearch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ClientToolSearchFunctionName(tc.tools, tc.input))
		})
	}
}

func TestResponsesMessageRoundTripsToolSearchOutputTools(t *testing.T) {
	raw := []byte(`{"id":"tso_1","type":"tool_search_output","call_id":"call_1","tools":[{"type":"namespace","name":"telemetry","tools":[{"type":"function","name":"query_loki_logs","description":"query loki","parameters":{"type":"object","properties":{"run_id":{"type":"string"}}}}]}]}`)

	var msg ResponsesMessage
	if err := Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal tool_search_output: %v", err)
	}
	if msg.Type == nil || *msg.Type != ResponsesMessageTypeToolSearchOutput {
		t.Fatalf("expected tool_search_output type, got %#v", msg.Type)
	}
	if len(msg.ToolSearchOutputTools) == 0 {
		t.Fatalf("expected raw tools to be captured, got none")
	}

	encoded, err := MarshalSorted(msg)
	if err != nil {
		t.Fatalf("marshal tool_search_output: %v", err)
	}
	for _, want := range []string{`"type":"namespace"`, `"type":"function"`, `"name":"query_loki_logs"`} {
		if !strings.Contains(string(encoded), want) {
			t.Fatalf("expected re-emitted tools to contain %s, got %s", want, encoded)
		}
	}
}

func TestResponsesMessageMarshalsToolSearchOutputArgumentsAsObject(t *testing.T) {
	toolSearchOutputType := ResponsesMessageTypeToolSearchOutput
	callID := "call_1"
	args := `{"query":"loki"}`
	tools := json.RawMessage(`[{"type":"namespace","name":"telemetry","tools":[{"type":"function","name":"query_loki_logs"}]}]`)
	msg := ResponsesMessage{
		Type:                  &toolSearchOutputType,
		ToolSearchOutputTools: tools,
		ResponsesToolMessage:  &ResponsesToolMessage{CallID: &callID, Arguments: &args},
	}

	encoded, err := MarshalSorted(msg)
	if err != nil {
		t.Fatalf("marshal tool_search_output: %v", err)
	}
	if !strings.Contains(string(encoded), `"arguments":{"query":"loki"}`) {
		t.Fatalf("expected object-valued arguments, got %s", encoded)
	}
	if strings.Contains(string(encoded), `"arguments":"`) {
		t.Fatalf("tool_search_output arguments must not be stringified, got %s", encoded)
	}
}

// TestDeepCopyResponsesMessagePreservesRawPreserved verifies that a raw-preserved
// item survives the copy. rawPreserved is unexported, so a copy that misses it
// re-marshals field-by-field and reduces the item to just its type.
func TestDeepCopyResponsesMessagePreservesRawPreserved(t *testing.T) {
	raw := `{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"exec","format":{"type":"grammar","syntax":"lark","definition":"start: x"}}]}`

	var msg ResponsesMessage
	if err := msg.UnmarshalJSON([]byte(raw)); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	encoded, err := DeepCopyResponsesMessage(msg).MarshalJSON()
	if err != nil {
		t.Fatalf("marshal copy: %v", err)
	}
	if string(encoded) != raw {
		t.Fatalf("copy did not round-trip verbatim:\n got: %s\nwant: %s", encoded, raw)
	}
}

// TestDeepCopyResponsesMessagePreservesCacheControls verifies cache breakpoints survive copy-on-write request transforms.
func TestDeepCopyResponsesMessagePreservesCacheControls(t *testing.T) {
	ttl := "1h"
	scope := "user"
	original := ResponsesMessage{
		Type:         Ptr(ResponsesMessageTypeFunctionCallOutput),
		CacheControl: &CacheControl{Type: CacheControlTypeEphemeral, TTL: &ttl, Scope: &scope},
		Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{
			Type:         ResponsesInputMessageContentBlockTypeText,
			Text:         Ptr("cacheable content"),
			CacheControl: &CacheControl{Type: CacheControlTypeEphemeral, TTL: &ttl, Scope: &scope},
		}}},
	}

	copied := DeepCopyResponsesMessage(original)
	cacheControls := [][2]*CacheControl{
		{original.CacheControl, copied.CacheControl},
		{original.Content.ContentBlocks[0].CacheControl, copied.Content.ContentBlocks[0].CacheControl},
	}
	for _, pair := range cacheControls {
		originalCacheControl, copiedCacheControl := pair[0], pair[1]
		if copiedCacheControl == nil {
			t.Fatal("deep copy dropped cache control")
		}
		if copiedCacheControl.Type != originalCacheControl.Type || copiedCacheControl.TTL == nil || originalCacheControl.TTL == nil || *copiedCacheControl.TTL != *originalCacheControl.TTL || copiedCacheControl.Scope == nil || originalCacheControl.Scope == nil || *copiedCacheControl.Scope != *originalCacheControl.Scope {
			t.Fatalf("cache control = %#v, want %#v", copiedCacheControl, originalCacheControl)
		}
		if copiedCacheControl == originalCacheControl {
			t.Error("copy aliases the original cache control struct")
		}
		if copiedCacheControl.TTL == originalCacheControl.TTL {
			t.Error("copy aliases the original cache control TTL")
		}
		if copiedCacheControl.Scope == originalCacheControl.Scope {
			t.Error("copy aliases the original cache control scope")
		}
	}
}

// TestDeepCopyResponsesMessagePreservesExtendedFields verifies newly supported Responses fields survive the shared copy path.
func TestDeepCopyResponsesMessagePreservesExtendedFields(t *testing.T) {
	fileType := "application/pdf"
	breakpointMode := "explicit"
	annotationIndex := 1
	annotationPage := 2
	annotationSource := "anthropic"
	annotationEncryptedIndex := "ciphertext"
	category := "safety"
	original := ResponsesMessage{
		ProviderNativeParts: json.RawMessage(`{"thoughtSignature":"opaque"}`),
		Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{
			Type:                                  ResponsesOutputMessageContentTypeText,
			ResponsesInputMessageContentBlockFile: &ResponsesInputMessageContentBlockFile{FileType: &fileType},
			Citations:                             &Citations{Enabled: Ptr(true)},
			PromptCacheBreakpoint:                 &PromptCacheBreakpoint{Mode: &breakpointMode},
			ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{Annotations: []ResponsesOutputMessageContentTextAnnotation{{
				Index:           &annotationIndex,
				StartCharIndex:  &annotationIndex,
				EndCharIndex:    &annotationIndex,
				StartPageNumber: &annotationPage,
				EndPageNumber:   &annotationPage,
				StartBlockIndex: &annotationIndex,
				EndBlockIndex:   &annotationIndex,
				Source:          &annotationSource,
				EncryptedIndex:  &annotationEncryptedIndex,
			}}},
			ResponsesOutputMessageContentRenderedContent: &ResponsesOutputMessageContentRenderedContent{RenderedContent: "rendered"},
			ResponsesOutputMessageContentCompaction:      &ResponsesOutputMessageContentCompaction{Summary: "summary"},
			ResponsesOutputMessageContentFallback: &ResponsesOutputMessageContentFallback{
				FromModel:       "claude-opus-5",
				ToModel:         "claude-sonnet-5",
				TriggerType:     "refusal",
				TriggerCategory: &category,
			},
		}}},
		ResponsesToolMessage: &ResponsesToolMessage{
			Action: &ResponsesToolMessageActionStruct{ResponsesToolCallActionStr: Ptr("generate")},
			ResponsesComputerToolCall: &ResponsesComputerToolCall{PendingSafetyChecks: []ResponsesComputerToolCallPendingSafetyCheck{{
				ID: "check_1", Code: "confirm", Message: "confirm action",
			}}},
			ResponsesComputerToolCallOutput: &ResponsesComputerToolCallOutput{AcknowledgedSafetyChecks: []ResponsesComputerToolCallAcknowledgedSafetyCheck{{
				ID: "check_1", Code: Ptr("confirm"), Message: Ptr("approved"),
			}}},
			ResponsesCodeInterpreterToolCall: &ResponsesCodeInterpreterToolCall{
				Code:        Ptr("print('hello')"),
				ContainerID: "container_1",
				Outputs: []ResponsesCodeInterpreterOutput{{
					ResponsesCodeInterpreterOutputLogs: &ResponsesCodeInterpreterOutputLogs{Type: "logs", Logs: "hello"},
				}},
			},
			ServerLabel: Ptr("repo"),
			ResponsesImageGenerationCall: &ResponsesImageGenerationCall{
				Result:        "image",
				Background:    Ptr("transparent"),
				OutputFormat:  Ptr("png"),
				Quality:       Ptr("high"),
				RevisedPrompt: Ptr("draw a cat"),
				Size:          Ptr("1024x1024"),
			},
			ResponsesMCPListTools: &ResponsesMCPListTools{Tools: []ResponsesMCPTool{{
				Name:        "read_file",
				InputSchema: map[string]any{"type": "object", "properties": map[string]any{"path": "string"}},
				Description: Ptr("read a file"),
				Annotations: &map[string]any{"readOnlyHint": true},
			}}},
			ResponsesMCPApprovalResponse: &ResponsesMCPApprovalResponse{
				ApprovalRequestID: "approval_1", Approve: true, Reason: Ptr("allowed"),
			},
			ResponsesAdvisorCall: &ResponsesAdvisorCall{
				ResultType:       "advisor_result",
				Text:             Ptr("advice"),
				EncryptedContent: Ptr("encrypted"),
				ErrorCode:        Ptr("none"),
				StopReason:       Ptr("end_turn"),
			},
			ResponsesToolSearchCall: &ResponsesToolSearchCall{ToolReferences: []string{"read_file"}},
			ResponsesCodeExecutionCall: &ResponsesCodeExecutionCall{
				ToolName: "bash_code_execution",
				Input:    Ptr(`{"command":"pwd"}`),
				Lines:    []string{"line one"},
				Files:    []ResponsesCodeExecutionFileOutput{{FileID: "file_1"}},
				Caller:   &ResponsesToolCaller{Type: "code_execution_20260120", ToolID: Ptr("tool_1")},
			},
		},
	}

	copied := DeepCopyResponsesMessage(original)
	if !reflect.DeepEqual(original, copied) {
		t.Fatalf("deep copy lost Responses fields\noriginal: %#v\ncopied: %#v", original, copied)
	}
	if &original.ProviderNativeParts[0] == &copied.ProviderNativeParts[0] {
		t.Fatal("copy aliases provider native parts")
	}
	if original.Content.ContentBlocks[0].ResponsesInputMessageContentBlockFile.FileType == copied.Content.ContentBlocks[0].ResponsesInputMessageContentBlockFile.FileType {
		t.Fatal("copy aliases file type")
	}
	if original.ResponsesToolMessage.Action.ResponsesToolCallActionStr == copied.ResponsesToolMessage.Action.ResponsesToolCallActionStr {
		t.Fatal("copy aliases bare tool action")
	}

	copied.ProviderNativeParts[0] = '['
	copied.ResponsesToolMessage.ResponsesMCPListTools.Tools[0].InputSchema["type"] = "array"
	copied.ResponsesToolMessage.ResponsesCodeExecutionCall.Lines[0] = "changed"
	if string(original.ProviderNativeParts) != `{"thoughtSignature":"opaque"}` {
		t.Fatal("mutating copied provider native parts changed the original")
	}
	if original.ResponsesToolMessage.ResponsesMCPListTools.Tools[0].InputSchema["type"] != "object" {
		t.Fatal("mutating copied MCP schema changed the original")
	}
	if original.ResponsesToolMessage.ResponsesCodeExecutionCall.Lines[0] != "line one" {
		t.Fatal("mutating copied code execution lines changed the original")
	}
}

// TestDeepCopyResponsesMessagePreservesNilMCPAnnotations verifies a non-nil annotations pointer to a nil map is copied without panicking or aliasing.
func TestDeepCopyResponsesMessagePreservesNilMCPAnnotations(t *testing.T) {
	annotations := map[string]any(nil)
	original := ResponsesMessage{
		ResponsesToolMessage: &ResponsesToolMessage{
			ResponsesMCPListTools: &ResponsesMCPListTools{Tools: []ResponsesMCPTool{{Annotations: &annotations}}},
		},
	}

	copied := DeepCopyResponsesMessage(original)
	copyAnnotations := copied.ResponsesToolMessage.ResponsesMCPListTools.Tools[0].Annotations
	if copyAnnotations == nil {
		t.Fatal("copy dropped annotations pointer")
	}
	if copyAnnotations == original.ResponsesToolMessage.ResponsesMCPListTools.Tools[0].Annotations {
		t.Fatal("copy aliases annotations pointer")
	}
	if *copyAnnotations != nil {
		t.Fatal("copy changed nil annotations map")
	}
}

// TestDeepCopyResponsesMessageCopiesCodeExecutionPointers verifies code-execution pointer fields do not alias the original message.
func TestDeepCopyResponsesMessageCopiesCodeExecutionPointers(t *testing.T) {
	originalCall := &ResponsesCodeExecutionCall{
		Input:              Ptr(`{"command":"pwd"}`),
		Stdout:             Ptr("output"),
		Stderr:             Ptr("error"),
		ReturnCode:         Ptr(1),
		EncryptedStdout:    Ptr("encrypted"),
		FileType:           Ptr("text"),
		FileContent:        Ptr("contents"),
		StartLine:          Ptr(1),
		NumLines:           Ptr(2),
		TotalLines:         Ptr(3),
		IsFileUpdate:       Ptr(true),
		OldStart:           Ptr(4),
		OldLines:           Ptr(5),
		NewStart:           Ptr(6),
		NewLines:           Ptr(7),
		Lines:              []string{"before", "after"},
		ErrorCode:          Ptr("unavailable"),
		Files:              []ResponsesCodeExecutionFileOutput{{FileID: "file_1"}},
		ContainerExpiresAt: Ptr("2026-10-01T00:00:00Z"),
		Caller:             &ResponsesToolCaller{Type: "code_execution_20260120", ToolID: Ptr("tool_1")},
	}
	original := ResponsesMessage{ResponsesToolMessage: &ResponsesToolMessage{ResponsesCodeExecutionCall: originalCall}}

	copied := DeepCopyResponsesMessage(original)
	copiedCall := copied.ResponsesToolMessage.ResponsesCodeExecutionCall
	if !reflect.DeepEqual(originalCall, copiedCall) {
		t.Fatalf("deep copy changed code-execution call\noriginal: %#v\ncopied: %#v", originalCall, copiedCall)
	}

	for _, field := range []string{
		"Input", "Stdout", "Stderr", "ReturnCode", "EncryptedStdout", "FileType", "FileContent",
		"StartLine", "NumLines", "TotalLines", "IsFileUpdate", "OldStart", "OldLines", "NewStart",
		"NewLines", "ErrorCode", "ContainerExpiresAt",
	} {
		originalPointer := reflect.ValueOf(originalCall).Elem().FieldByName(field)
		copiedPointer := reflect.ValueOf(copiedCall).Elem().FieldByName(field)
		if originalPointer.Pointer() == copiedPointer.Pointer() {
			t.Fatalf("copy aliases code-execution %s", field)
		}
	}
}

// A copied computer_call must not share its actions with the original: plugins edit
// their copy, and the edit must not reach the message other accumulators hold.
func TestDeepCopyResponsesMessageCopiesComputerActions(t *testing.T) {
	newAction := func() ResponsesComputerToolCallAction {
		return ResponsesComputerToolCallAction{
			Type: "click", X: Ptr(1), Y: Ptr(2), Button: Ptr("left"), ScrollX: Ptr(3), ScrollY: Ptr(4), Text: Ptr("hi"),
			Path: []ResponsesComputerToolCallActionPath{{X: 5, Y: 6}}, Keys: []string{"ctrl"}, Region: []int{7, 8, 9, 10},
		}
	}
	single := newAction()
	original := ResponsesMessage{
		Type: Ptr(ResponsesMessageTypeComputerCall),
		ResponsesToolMessage: &ResponsesToolMessage{
			Action:                    &ResponsesToolMessageActionStruct{ResponsesComputerToolCallAction: &single},
			ResponsesComputerToolCall: &ResponsesComputerToolCall{Actions: []ResponsesComputerToolCallAction{newAction()}},
		},
	}

	copied := DeepCopyResponsesMessage(original)
	for _, a := range []*ResponsesComputerToolCallAction{
		&copied.ResponsesToolMessage.ResponsesComputerToolCall.Actions[0],
		copied.ResponsesToolMessage.Action.ResponsesComputerToolCallAction,
	} {
		a.Type = "type"
		*a.X, *a.Y, *a.ScrollX, *a.ScrollY = 0, 0, 0, 0
		*a.Button, *a.Text = "right", "changed"
		a.Path[0].X, a.Keys[0], a.Region[0] = 0, "alt", 0
	}
	copied.ResponsesToolMessage.ResponsesComputerToolCall.Actions = append(copied.ResponsesToolMessage.ResponsesComputerToolCall.Actions, newAction())

	assert.Len(t, original.ResponsesToolMessage.ResponsesComputerToolCall.Actions, 1)
	assert.Equal(t, newAction(), original.ResponsesToolMessage.ResponsesComputerToolCall.Actions[0], "actions entry changed through the copy")
	assert.Equal(t, newAction(), *original.ResponsesToolMessage.Action.ResponsesComputerToolCallAction, "single action changed through the copy")
}

func TestDeepCopyResponsesMessagePreservesToolSearchFields(t *testing.T) {
	toolSearchOutputType := ResponsesMessageTypeToolSearchOutput
	callID := "call_1"
	name := "query_loki_logs"
	namespace := "telemetry"
	args := `{"query":"loki"}`
	execution := "client"
	tools := json.RawMessage(`[{"type":"namespace","name":"telemetry","tools":[{"type":"function","name":"query_loki_logs"}]}]`)

	copied := DeepCopyResponsesMessage(ResponsesMessage{
		Type:                  &toolSearchOutputType,
		ToolSearchOutputTools: tools,
		ResponsesToolMessage: &ResponsesToolMessage{
			CallID:    &callID,
			Name:      &name,
			Namespace: &namespace,
			Arguments: &args,
			Execution: &execution,
		},
	})

	if copied.ToolSearchOutputTools == nil || string(copied.ToolSearchOutputTools) != string(tools) {
		t.Fatalf("expected raw tool_search_output tools to survive copy, got %s", copied.ToolSearchOutputTools)
	}
	if copied.ResponsesToolMessage == nil || copied.Namespace == nil || *copied.Namespace != namespace {
		t.Fatalf("expected namespace to survive copy, got %#v", copied.ResponsesToolMessage)
	}
	if copied.Execution == nil || *copied.Execution != execution {
		t.Fatalf("expected execution to survive copy, got %#v", copied.ResponsesToolMessage)
	}
}

// TestResponsesMessagePreservesAdditionalTools verifies that codex
// `additional_tools` input items (sent for code-mode models such as
// gpt-5.6-sol) round-trip byte-identically. These items carry a `tools` array
// whose entries have their own `type` discriminators (custom / function /
// namespace with nested tool lists); a typed decode promotes the array into
// the embedded mcp_list_tools fields and strips `type`, making OpenAI reject
// the forwarded request with "Missing required parameter:
// 'input[0].tools[0].type'".
func TestResponsesMessagePreservesAdditionalTools(t *testing.T) {
	raw := `{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"apply_patch","description":"Apply a patch"},{"type":"function","name":"shell","description":"Runs a shell command","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}},{"type":"namespace","name":"repo_tools","description":"Repository helper tools","tools":[{"type":"function","name":"open_file","description":"Open a file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}]}]}`

	var msg ResponsesMessage
	if err := Unmarshal([]byte(raw), &msg); err != nil {
		t.Fatalf("unmarshal additional_tools item: %v", err)
	}
	if msg.Type == nil || *msg.Type != ResponsesMessageTypeAdditionalTools {
		t.Fatalf("expected additional_tools item, got %#v", msg.Type)
	}
	encoded, err := MarshalSorted(msg)
	if err != nil {
		t.Fatalf("marshal preserved additional_tools item: %v", err)
	}
	if string(encoded) != raw {
		t.Fatalf("expected item to round-trip verbatim\nwant: %s\ngot:  %s", raw, encoded)
	}

	// A reused receiver must not leak preserved bytes into the next decode.
	if err := Unmarshal([]byte(`{"type":"message","role":"user","content":"hi"}`), &msg); err != nil {
		t.Fatalf("unmarshal follow-up message: %v", err)
	}
	encoded, err = MarshalSorted(msg)
	if err != nil {
		t.Fatalf("marshal follow-up message: %v", err)
	}
	if strings.Contains(string(encoded), "additional_tools") {
		t.Fatalf("expected reused receiver to drop preserved bytes, got %s", encoded)
	}
}

// TestResponsesMessagePreservesConfigurationUpdate pins #8616: OpenAI's configuration_update
// item carries its effort under `reasoning`, which the typed decode has no field for, so the
// item must round-trip verbatim or OpenAI rejects it with "Missing required parameter:
// 'input[0].reasoning'".
func TestResponsesMessagePreservesConfigurationUpdate(t *testing.T) {
	raw := `{"reasoning":{"effort":"high"},"type":"configuration_update"}`

	var msg ResponsesMessage
	if err := Unmarshal([]byte(raw), &msg); err != nil {
		t.Fatalf("unmarshal configuration_update item: %v", err)
	}
	if msg.Type == nil || *msg.Type != ResponsesMessageType("configuration_update") {
		t.Fatalf("expected configuration_update item, got %#v", msg.Type)
	}
	encoded, err := MarshalSorted(msg)
	if err != nil {
		t.Fatalf("marshal configuration_update item: %v", err)
	}
	if string(encoded) != raw {
		t.Fatalf("expected item to round-trip verbatim\nwant: %s\ngot:  %s", raw, encoded)
	}
}

func TestResponsesMessagePreservesOpenAIPhase(t *testing.T) {
	raw := []byte(`{"id":"msg_123","type":"message","status":"in_progress","content":[],"phase":"final_answer","role":"assistant"}`)

	var msg ResponsesMessage
	if err := Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal responses message: %v", err)
	}

	if msg.Phase == nil || *msg.Phase != "final_answer" {
		t.Fatalf("expected phase to survive unmarshal, got %#v", msg.Phase)
	}

	encoded, err := MarshalSorted(msg)
	if err != nil {
		t.Fatalf("marshal responses message: %v", err)
	}
	if !strings.Contains(string(encoded), `"phase":"final_answer"`) {
		t.Fatalf("expected encoded message to contain phase, got %s", encoded)
	}
}

// TestWithDefaultsStripsCodeExecutionCarry verifies that WithDefaults() (the
// normalized provider-format converters, e.g. openai/v1/responses) drops the
// Anthropic-only code-execution fidelity carry while keeping the neutral
// code_interpreter_call view — and does not mutate the source response (the raw
// Bifrost superset path keeps the carry).
func TestWithDefaultsStripsCodeExecutionCarry(t *testing.T) {
	code := "print(1)"
	resp := &BifrostResponsesResponse{
		ID: Ptr("resp_1"),
		Output: []ResponsesMessage{
			{
				Type: Ptr(ResponsesMessageTypeCodeInterpreterCall),
				ID:   Ptr("ci_1"),
				ResponsesToolMessage: &ResponsesToolMessage{
					CallID:                           Ptr("ci_1"),
					ResponsesCodeInterpreterToolCall: &ResponsesCodeInterpreterToolCall{Code: &code, ContainerID: "cntr_1"},
					ResponsesCodeExecutionCall:       &ResponsesCodeExecutionCall{ToolName: "bash_code_execution", Stdout: Ptr("hi\n")},
				},
			},
		},
	}

	normalized := resp.WithDefaults()

	// Normalized output: carry gone, neutral view intact.
	tm := normalized.Output[0].ResponsesToolMessage
	if tm.ResponsesCodeExecutionCall != nil {
		t.Error("WithDefaults leaked the code-execution carry into normalized output")
	}
	if tm.ResponsesCodeInterpreterToolCall == nil || tm.ResponsesCodeInterpreterToolCall.ContainerID != "cntr_1" {
		t.Error("WithDefaults dropped the neutral code_interpreter_call view")
	}

	// Source response (raw superset) must be untouched.
	if resp.Output[0].ResponsesToolMessage.ResponsesCodeExecutionCall == nil {
		t.Error("WithDefaults mutated the source response — superset lost the carry")
	}

	encoded, err := Marshal(normalized)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(encoded), "code_execution_") {
		t.Errorf("normalized JSON still contains code_execution_* fields:\n%s", encoded)
	}
}

// TestStreamWithDefaultsStripsCodeExecutionCarry verifies the streaming converter
// drops the code-execution carry from output_item.added / output_item.done items
// (the streaming analog of the non-streaming Output strip).
func TestStreamWithDefaultsStripsCodeExecutionCarry(t *testing.T) {
	mkItem := func() *ResponsesMessage {
		return &ResponsesMessage{
			Type: Ptr(ResponsesMessageTypeCodeInterpreterCall),
			ID:   Ptr("ci_1"),
			ResponsesToolMessage: &ResponsesToolMessage{
				CallID:                           Ptr("ci_1"),
				ResponsesCodeInterpreterToolCall: &ResponsesCodeInterpreterToolCall{ContainerID: "cntr_1"},
				ResponsesCodeExecutionCall:       &ResponsesCodeExecutionCall{ToolName: "bash_code_execution"},
			},
		}
	}

	for _, typ := range []ResponsesStreamResponseType{
		ResponsesStreamResponseTypeOutputItemAdded,
		ResponsesStreamResponseTypeOutputItemDone,
	} {
		src := &BifrostResponsesStreamResponse{Type: typ, Item: mkItem()}
		out := src.WithDefaults()

		if out.Item.ResponsesToolMessage.ResponsesCodeExecutionCall != nil {
			t.Errorf("%s: leaked code-execution carry on streamed item", typ)
		}
		if out.Item.ResponsesToolMessage.ResponsesCodeInterpreterToolCall == nil {
			t.Errorf("%s: dropped neutral code_interpreter_call view", typ)
		}
		if src.Item.ResponsesToolMessage.ResponsesCodeExecutionCall == nil {
			t.Errorf("%s: mutated source item — superset stream lost the carry", typ)
		}

		encoded, err := Marshal(out)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(encoded), "code_execution_") {
			t.Errorf("%s: normalized stream JSON still has code_execution_*:\n%s", typ, encoded)
		}
	}
}

// TestStreamWithDefaultsPreservesExtraFields pins parity with the non-streaming
// WithDefaults: provider-format stream routes must not zero the chunk's extra_fields.
func TestStreamWithDefaultsPreservesExtraFields(t *testing.T) {
	extra := BifrostResponseExtraFields{
		RequestType: ResponsesStreamRequest,
		RoutingInfo: RoutingInfo{Provider: Vertex, Model: "claude-sonnet-5-5", Key: "vertex-key"},
		Provider:    Vertex,
		Latency:     42,
		ChunkIndex:  5,
	}
	src := &BifrostResponsesStreamResponse{
		Type:        ResponsesStreamResponseTypeOutputTextDelta,
		Delta:       new("hi"),
		ExtraFields: extra,
	}

	out := src.WithDefaults()
	require.NotNil(t, out)
	assert.Equal(t, extra, out.ExtraFields)

	encoded, err := Marshal(out)
	require.NoError(t, err)
	assert.Equal(t, string(ResponsesStreamRequest), gjson.GetBytes(encoded, "extra_fields.request_type").String(), string(encoded))
	assert.Equal(t, string(Vertex), gjson.GetBytes(encoded, "extra_fields.routing_info.provider").String(), string(encoded))
	assert.Equal(t, int64(5), gjson.GetBytes(encoded, "extra_fields.chunk_index").Int(), string(encoded))
}

// TestCustomToolInputDoneRoundTrip preserves the terminal input clients compare with streamed custom-tool deltas.
func TestCustomToolInputDoneRoundTrip(t *testing.T) {
	raw := []byte(`{"type":"response.custom_tool_call_input.done","item_id":"tool1","output_index":0,"input":"grep alice@example.com"}`)
	var response BifrostResponsesStreamResponse
	if err := Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	output, err := json.Marshal(response.WithDefaults())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(output, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["input"] != "grep alice@example.com" {
		t.Fatalf("terminal input lost: %s", output)
	}
}

// TestDeepCopyResponsesMessageCustomInput preserves custom input without sharing mutable tool state.
func TestDeepCopyResponsesMessageCustomInput(t *testing.T) {
	for _, input := range []string{"", "grep alice@example.com"} {
		t.Run(input, func(t *testing.T) {
			original := ResponsesMessage{
				Type: Ptr(ResponsesMessageTypeCustomToolCall),
				ResponsesToolMessage: &ResponsesToolMessage{
					Name:                    Ptr("bash"),
					ResponsesCustomToolCall: &ResponsesCustomToolCall{Input: input},
				},
			}
			copied := DeepCopyResponsesMessage(original)
			if copied.ResponsesToolMessage == nil || copied.ResponsesCustomToolCall == nil {
				t.Fatal("copy lost custom tool input")
			}
			if copied.ResponsesCustomToolCall.Input != input {
				t.Fatalf("input = %q, want %q", copied.ResponsesCustomToolCall.Input, input)
			}
			copied.ResponsesCustomToolCall.Input = "redacted"
			if original.ResponsesCustomToolCall.Input != input {
				t.Fatal("changing copied input mutated the original")
			}
		})
	}
}

// A per-part media resolution is replayed to the provider verbatim, so DeepCopyResponsesMessage
// must carry it across -- and must not alias it, since the copy and the original can be sent on
// different attempts of the same request.
func TestDeepCopyResponsesMessagePreservesMediaResolution(t *testing.T) {
	messageType := ResponsesMessageTypeMessage
	role := ResponsesInputMessageRoleUser
	imageURL := "data:image/jpeg;base64,/9j/4AAQSkZJRg=="
	numTokens := int32(512)

	original := ResponsesMessage{
		Type: &messageType,
		Role: &role,
		Content: &ResponsesMessageContent{
			ContentBlocks: []ResponsesMessageContentBlock{{
				Type:                                   ResponsesInputMessageContentBlockTypeImage,
				ResponsesInputMessageContentBlockImage: &ResponsesInputMessageContentBlockImage{ImageURL: &imageURL},
				MediaResolution:                        &MediaResolution{Level: "MEDIA_RESOLUTION_ULTRA_HIGH", NumTokens: &numTokens},
			}},
		},
	}

	copied := DeepCopyResponsesMessage(original)
	got := copied.Content.ContentBlocks[0].MediaResolution
	if got == nil {
		t.Fatal("deep copy dropped the media resolution")
	}
	if got.Level != "MEDIA_RESOLUTION_ULTRA_HIGH" {
		t.Fatalf("level = %q, want MEDIA_RESOLUTION_ULTRA_HIGH", got.Level)
	}
	if got == original.Content.ContentBlocks[0].MediaResolution {
		t.Error("copy aliases the original media resolution struct")
	}
	if got.NumTokens == nil {
		t.Fatal("deep copy dropped numTokens")
	}
	if got.NumTokens == original.Content.ContentBlocks[0].MediaResolution.NumTokens {
		t.Error("copy aliases the original numTokens pointer")
	}
	if *got.NumTokens != 512 {
		t.Fatalf("numTokens = %d, want 512", *got.NumTokens)
	}
}

func TestDeepCopyResponsesMessagePreservesVideoMetadata(t *testing.T) {
	messageType := ResponsesMessageTypeMessage
	role := ResponsesInputMessageRoleUser
	fileURL := "https://www.youtube.com/watch?v=abc123"

	original := ResponsesMessage{
		Type: &messageType,
		Role: &role,
		Content: &ResponsesMessageContent{
			ContentBlocks: []ResponsesMessageContentBlock{{
				Type:                                  ResponsesInputMessageContentBlockTypeFile,
				ResponsesInputMessageContentBlockFile: &ResponsesInputMessageContentBlockFile{FileURL: &fileURL},
				VideoMetadata:                         &VideoMetadata{FPS: new(2.0), StartOffset: new("2s"), EndOffset: new("12s")},
			}},
		},
	}

	copied := DeepCopyResponsesMessage(original)
	got := copied.Content.ContentBlocks[0].VideoMetadata
	want := original.Content.ContentBlocks[0].VideoMetadata
	if got == nil {
		t.Fatal("deep copy dropped the video metadata")
	}
	if got == want || got.FPS == want.FPS || got.StartOffset == want.StartOffset || got.EndOffset == want.EndOffset {
		t.Error("copy aliases the original video metadata")
	}
	if got.FPS == nil || *got.FPS != 2 || got.StartOffset == nil || *got.StartOffset != "2s" || got.EndOffset == nil || *got.EndOffset != "12s" {
		t.Fatalf("video metadata = %+v, want fps 2, 2s..12s", got)
	}
}

// TestResponsesWebSearchSourceRoundTrip pins web_search_call action sources
// through a decode -> re-encode cycle. OpenAI's hosted web search can return
// specialized API sources ({"type":"api","name":"oai-weather"}) that carry a
// name and no URL; they must survive the round-trip without losing the name or
// fabricating an empty url.
func TestResponsesWebSearchSourceRoundTrip(t *testing.T) {
	roundTripSource := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		var msg ResponsesMessage
		if err := Unmarshal([]byte(raw), &msg); err != nil {
			t.Fatalf("unmarshal web_search_call: %v", err)
		}
		encoded, err := MarshalSorted(msg)
		if err != nil {
			t.Fatalf("marshal web_search_call: %v", err)
		}
		var out struct {
			Action struct {
				Sources []map[string]any `json:"sources"`
			} `json:"action"`
		}
		if err := json.Unmarshal(encoded, &out); err != nil {
			t.Fatalf("unmarshal encoded web_search_call: %v", err)
		}
		if len(out.Action.Sources) != 1 {
			t.Fatalf("expected 1 source after round-trip, got %d (encoded: %s)", len(out.Action.Sources), encoded)
		}
		return out.Action.Sources[0]
	}

	t.Run("api source keeps name and gains no url", func(t *testing.T) {
		raw := `{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search","queries":["weather in paris"],"sources":[{"type":"api","name":"oai-weather"}]}}`

		source := roundTripSource(t, raw)
		if source["type"] != "api" {
			t.Fatalf("expected source type %q, got %v", "api", source["type"])
		}
		if source["name"] != "oai-weather" {
			t.Fatalf("expected source name %q, got %v", "oai-weather", source["name"])
		}
		if _, ok := source["url"]; ok {
			t.Fatalf("expected no url key on an api source, got %v", source["url"])
		}
	})

	t.Run("url source round-trips unchanged", func(t *testing.T) {
		raw := `{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search","queries":["weather in paris"],"sources":[{"type":"url","url":"https://example.com"}]}}`

		source := roundTripSource(t, raw)
		if source["type"] != "url" {
			t.Fatalf("expected source type %q, got %v", "url", source["type"])
		}
		if source["url"] != "https://example.com" {
			t.Fatalf("expected source url %q, got %v", "https://example.com", source["url"])
		}
		if _, ok := source["name"]; ok {
			t.Fatalf("expected no name key on a plain url source, got %v", source["name"])
		}
	})
}

// TestResponsesOpenAIWireShapes pins OpenAI Responses shapes that previously failed
// to decode or re-encoded lossily: each input must survive an unmarshal/marshal
// round trip unchanged.
func TestResponsesOpenAIWireShapes(t *testing.T) {
	assertRoundTrip := func(t *testing.T, v any, in string) {
		t.Helper()
		if err := Unmarshal([]byte(in), v); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		out, err := MarshalSorted(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var got, want any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("decode output: %v", err)
		}
		if err := json.Unmarshal([]byte(in), &want); err != nil {
			t.Fatalf("decode input: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round trip mismatch\n got: %s\nwant: %s", out, in)
		}
	}

	t.Run("mcp_approval_response_keeps_approval_request_id", func(t *testing.T) {
		assertRoundTrip(t, &ResponsesMessage{}, `{"type":"mcp_approval_response","approval_request_id":"mcpr_1","approve":true,"reason":"ok"}`)
	})

	t.Run("mcp_call_structured_errors", func(t *testing.T) {
		for _, tc := range []struct{ in, text string }{
			{`{"type":"mcp_call","id":"mcp_1","name":"search","arguments":"{}","error":{"type":"mcp_protocol_error","code":-32602,"message":"bad params"}}`, "bad params"},
			{`{"type":"mcp_call","id":"mcp_2","name":"search","arguments":"{}","error":{"type":"http_error","code":502,"message":"upstream down"}}`, "upstream down"},
			{`{"type":"mcp_call","id":"mcp_3","name":"search","arguments":"{}","error":{"type":"mcp_tool_execution_error","content":[{"type":"text","text":"boom"}]}}`, `[{"type":"text","text":"boom"}]`},
			{`{"type":"mcp_call","id":"mcp_4","name":"search","arguments":"{}","error":"legacy string"}`, "legacy string"},
		} {
			msg := &ResponsesMessage{}
			assertRoundTrip(t, msg, tc.in)
			if got := msg.ResponsesToolMessage.Error.Text(); got != tc.text {
				t.Fatalf("Text() = %q, want %q", got, tc.text)
			}
		}
	})

	t.Run("conversation_accepts_string_and_object", func(t *testing.T) {
		assertRoundTrip(t, &ResponsesParameters{}, `{"conversation":"conv_1"}`)
		assertRoundTrip(t, &ResponsesParameters{}, `{"conversation":{"id":"conv_1"}}`)
	})

	t.Run("reused_conversation_clears_previous_union_arm", func(t *testing.T) {
		var conversation ResponsesResponseConversation
		if err := Unmarshal([]byte(`{"id":"conv_1"}`), &conversation); err != nil {
			t.Fatalf("unmarshal object conversation: %v", err)
		}
		if err := Unmarshal([]byte(`"conv_2"`), &conversation); err != nil {
			t.Fatalf("unmarshal string conversation into reused receiver: %v", err)
		}
		if conversation.ResponsesResponseConversationStruct != nil ||
			conversation.ResponsesResponseConversationStr == nil ||
			*conversation.ResponsesResponseConversationStr != "conv_2" {
			t.Fatalf("reused conversation retained stale object arm: %#v", conversation)
		}

		if err := Unmarshal([]byte(`{"id":"conv_3"}`), &conversation); err != nil {
			t.Fatalf("unmarshal object conversation into reused receiver: %v", err)
		}
		if conversation.ResponsesResponseConversationStr != nil ||
			conversation.ResponsesResponseConversationStruct == nil ||
			conversation.ResponsesResponseConversationStruct.ID != "conv_3" {
			t.Fatalf("reused conversation retained stale string arm: %#v", conversation)
		}
	})

	t.Run("mcp_allowed_tools_accepts_array_and_filter", func(t *testing.T) {
		assertRoundTrip(t, &ResponsesTool{}, `{"type":"mcp","server_label":"docs","server_url":"https://mcp.example.com","allowed_tools":["search","fetch"]}`)
		assertRoundTrip(t, &ResponsesTool{}, `{"type":"mcp","server_label":"docs","server_url":"https://mcp.example.com","allowed_tools":{"read_only":true,"tool_names":["search"]}}`)
	})

	t.Run("reused_tool_error_clears_previous_union_arm", func(t *testing.T) {
		var toolError ResponsesToolMessageError
		if err := Unmarshal([]byte(`{"type":"http_error","code":502}`), &toolError); err != nil {
			t.Fatalf("unmarshal structured error: %v", err)
		}
		if err := Unmarshal([]byte(`"legacy"`), &toolError); err != nil {
			t.Fatalf("unmarshal string error into reused receiver: %v", err)
		}
		if toolError.ResponsesToolMessageErrorStruct != nil || toolError.ResponsesToolMessageErrorStr == nil || *toolError.ResponsesToolMessageErrorStr != "legacy" {
			t.Fatalf("reused error retained stale union state: %#v", toolError)
		}

		if err := Unmarshal([]byte(`{"type":"mcp_protocol_error"}`), &toolError); err != nil {
			t.Fatalf("unmarshal structured error into reused receiver: %v", err)
		}
		if toolError.ResponsesToolMessageErrorStr != nil || toolError.ResponsesToolMessageErrorStruct == nil {
			t.Fatalf("reused error retained stale string arm: %#v", toolError)
		}
	})

	t.Run("reused_allowed_tools_clears_previous_union_arm", func(t *testing.T) {
		var allowed ResponsesToolMCPAllowedTools
		if err := Unmarshal([]byte(`{"read_only":true}`), &allowed); err != nil {
			t.Fatalf("unmarshal filter: %v", err)
		}
		if err := Unmarshal([]byte(`["search"]`), &allowed); err != nil {
			t.Fatalf("unmarshal names into reused receiver: %v", err)
		}
		if allowed.Filter != nil || !reflect.DeepEqual(allowed.ToolNames, []string{"search"}) {
			t.Fatalf("reused allowed_tools retained stale union state: %#v", allowed)
		}

		if err := Unmarshal([]byte(`{"tool_names":["fetch"]}`), &allowed); err != nil {
			t.Fatalf("unmarshal filter into reused receiver: %v", err)
		}
		if allowed.ToolNames != nil || allowed.Filter == nil || !reflect.DeepEqual(allowed.Filter.ToolNames, []string{"fetch"}) {
			t.Fatalf("reused allowed_tools retained stale names arm: %#v", allowed)
		}
	})

	t.Run("file_search_in_and_nin_filters", func(t *testing.T) {
		assertRoundTrip(t, &ResponsesTool{}, `{"type":"file_search","vector_store_ids":["vs_1"],"filters":{"type":"and","filters":[{"type":"in","key":"region","value":["us","eu"]},{"type":"nin","key":"year","value":[2023,2024]}]}}`)
	})
}

func TestResponsesToolMessageErrorClassification(t *testing.T) {
	tests := []struct {
		name string
		err  *ResponsesToolMessageError
		want bool
	}{
		{name: "absent", err: nil, want: false},
		{name: "empty legacy string", err: &ResponsesToolMessageError{ResponsesToolMessageErrorStr: Ptr("")}, want: false},
		{name: "legacy string", err: &ResponsesToolMessageError{ResponsesToolMessageErrorStr: Ptr("failed")}, want: true},
		{name: "empty structured error", err: &ResponsesToolMessageError{ResponsesToolMessageErrorStruct: &ResponsesToolMessageErrorStruct{}}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.IsError(); got != tt.want {
				t.Fatalf("IsError() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDeepCopyResponsesMessageCopiesStructuredErrorPointers(t *testing.T) {
	original := ResponsesMessage{ResponsesToolMessage: &ResponsesToolMessage{Error: &ResponsesToolMessageError{
		ResponsesToolMessageErrorStruct: &ResponsesToolMessageErrorStruct{
			Type: "http_error", Code: Ptr(502), Message: Ptr("upstream failed"), Content: json.RawMessage(`{"retryable":true}`),
		},
	}}}

	copied := DeepCopyResponsesMessage(original)
	originalError := original.ResponsesToolMessage.Error.ResponsesToolMessageErrorStruct
	copiedError := copied.ResponsesToolMessage.Error.ResponsesToolMessageErrorStruct
	if copiedError == nil {
		t.Fatal("deep copy dropped structured error")
	}
	if copiedError == originalError || copiedError.Code == originalError.Code || copiedError.Message == originalError.Message {
		t.Fatal("deep copy aliases structured error fields")
	}
	if len(copiedError.Content) > 0 && &copiedError.Content[0] == &originalError.Content[0] {
		t.Fatal("deep copy aliases structured error content")
	}

	*copiedError.Code = 503
	*copiedError.Message = "changed"
	copiedError.Content[2] = 'x'
	if *originalError.Code != 502 || *originalError.Message != "upstream failed" || string(originalError.Content) != `{"retryable":true}` {
		t.Fatalf("mutating copied error changed original: %#v", originalError)
	}
}

// TestResponsesToolOpenAIFields pins the OpenAI tool fields async (function and
// custom), output_schema (function) and tunnel_id (MCP) through a round trip,
// including function tools nested in a namespace.
func TestResponsesToolOpenAIFields(t *testing.T) {
	for _, in := range []string{
		`{"type":"function","name":"get_weather","async":true,"parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]},"strict":true,"output_schema":{"type":"object","properties":{"temp":{"type":"number","exclusiveMinimum":-273}},"const":"x"}}`,
		`{"type":"custom","name":"run_job","async":false,"format":{"type":"text"}}`,
		`{"type":"mcp","server_label":"internal","tunnel_id":"tunnel_0123456789abcdef0123456789abcdef","require_approval":"never"}`,
		`{"type":"namespace","name":"jobs","description":"Job tools","tools":[{"type":"function","name":"start","async":true,"parameters":{"type":"object","properties":{}},"strict":false,"output_schema":{"type":"string"}}]}`,
	} {
		var tool ResponsesTool
		if err := Unmarshal([]byte(in), &tool); err != nil {
			t.Fatalf("unmarshal %s: %v", in, err)
		}
		out, err := MarshalSorted(tool)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var got, want any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("decode output: %v", err)
		}
		if err := json.Unmarshal([]byte(in), &want); err != nil {
			t.Fatalf("decode input: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round trip mismatch\n got: %s\nwant: %s", out, in)
		}
	}
}

// TestResponsesToolCallAsyncSurvives pins async on function_call and
// custom_tool_call items. A replayed pending async call without it is rejected by
// OpenAI with "No tool output found for function call".
func TestResponsesToolCallAsyncSurvives(t *testing.T) {
	for _, in := range []string{
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Paris\"}","async":true,"status":"completed"}`,
		`{"type":"custom_tool_call","call_id":"call_2","name":"run_job","input":"go","async":true}`,
	} {
		var msg ResponsesMessage
		if err := Unmarshal([]byte(in), &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		out, err := MarshalSorted(msg)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var got, want any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("decode output: %v", err)
		}
		if err := json.Unmarshal([]byte(in), &want); err != nil {
			t.Fatalf("decode input: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round trip mismatch\n got: %s\nwant: %s", out, in)
		}

		copied := DeepCopyResponsesMessage(msg)
		if copied.ResponsesToolMessage.Async == nil || !*copied.ResponsesToolMessage.Async {
			t.Fatalf("deep copy lost async: %s", in)
		}
		if copied.ResponsesToolMessage.Async == msg.ResponsesToolMessage.Async {
			t.Fatalf("deep copy aliases the async pointer: %s", in)
		}
	}
}

// TestResponsesFunctionCallEncryptedArgsSurvive pins encrypted_function_args on
// function_call items, including the empty list: Codex reads [] as "no argument is
// encrypted", and an absent or null field as encrypted.
func TestResponsesFunctionCallEncryptedArgsSurvive(t *testing.T) {
	for _, in := range []string{
		`{"type":"function_call","call_id":"call_1","name":"spawn_agent","namespace":"collaboration","arguments":"{\"message\":\"hi\"}","encrypted_function_args":[]}`,
		`{"type":"function_call","call_id":"call_2","name":"spawn_agent","namespace":"collaboration","arguments":"{}","encrypted_function_args":["gAAAAB"]}`,
		`{"type":"function_call","call_id":"call_3","name":"get_weather","arguments":"{}"}`,
	} {
		var msg ResponsesMessage
		if err := Unmarshal([]byte(in), &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		for name, item := range map[string]ResponsesMessage{"original": msg, "deep copy": DeepCopyResponsesMessage(msg)} {
			out, err := MarshalSorted(item)
			if err != nil {
				t.Fatalf("%s: marshal: %v", name, err)
			}
			var got, want any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("%s: decode output: %v", name, err)
			}
			if err := json.Unmarshal([]byte(in), &want); err != nil {
				t.Fatalf("%s: decode input: %v", name, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: round trip mismatch\n got: %s\nwant: %s", name, out, in)
			}
		}
	}
}

// The Responses API carries tool_usage at the top level; internally it rides on usage for pricing.
func TestBifrostResponsesResponseToolUsageIsTopLevelOnTheWire(t *testing.T) {
	body := `{"id":"resp_1","object":"response","created_at":1,"status":"completed","output":[],
		"tool_usage":{"web_search":{"num_requests":2}},
		"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`
	var resp BifrostResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	require.NotNil(t, resp.Usage.ToolUsage, "top-level tool_usage must reach usage for pricing")
	assert.Equal(t, 2, resp.Usage.ToolUsage.WebSearch.NumRequests)
	require.NotNil(t, resp.ToolUsage)
	assert.Equal(t, 2, resp.ToolUsage.WebSearch.NumRequests)

	// Marshal must not mutate the caller's response.
	defer func() { assert.NotNil(t, resp.Usage.ToolUsage, "marshal cleared the caller's usage.tool_usage") }()

	out, err := json.Marshal(resp)
	require.NoError(t, err)
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(out, &wire))
	assert.JSONEq(t, `{"web_search":{"num_requests":2}}`, string(wire["tool_usage"]))
	assert.NotContains(t, string(wire["usage"]), "tool_usage", "usage must not carry tool_usage on the wire")

	// Streamed response.completed nests the response; same shape inside it.
	event := BifrostResponsesStreamResponse{Type: ResponsesStreamResponseTypeCompleted, Response: &resp}
	out, err = json.Marshal(event)
	require.NoError(t, err)
	var streamed struct {
		Response map[string]json.RawMessage `json:"response"`
	}
	require.NoError(t, json.Unmarshal(out, &streamed))
	assert.JSONEq(t, `{"web_search":{"num_requests":2}}`, string(streamed.Response["tool_usage"]))
	assert.NotContains(t, string(streamed.Response["usage"]), "tool_usage")

	// Set only on usage (how providers fill it): still sent top-level only.
	out, err = json.Marshal(BifrostResponsesResponse{Usage: &ResponsesResponseUsage{TotalTokens: 1, ToolUsage: &ToolUsage{WebSearch: &WebSearchToolUsage{NumRequests: 4}}}})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(out, &wire))
	assert.JSONEq(t, `{"web_search":{"num_requests":4}}`, string(wire["tool_usage"]))
	assert.NotContains(t, string(wire["usage"]), "tool_usage")

	// A response without tool usage emits no tool_usage key.
	out, err = json.Marshal(BifrostResponsesResponse{Usage: &ResponsesResponseUsage{TotalTokens: 1}})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "tool_usage")

	// Round trip through the stream event parser too.
	var parsed BifrostResponsesStreamResponse
	require.NoError(t, json.Unmarshal([]byte(`{"type":"response.completed","sequence_number":3,"response":`+body+`}`), &parsed))
	assert.Equal(t, 2, parsed.Response.Usage.ToolUsage.WebSearch.NumRequests)
}

func TestDeepCopyResponsesMessagePreservesGuardContent(t *testing.T) {
	messageType := ResponsesMessageTypeMessage
	role := ResponsesInputMessageRoleUser
	text := "What is the capital of France?"

	original := ResponsesMessage{
		Type: &messageType,
		Role: &role,
		Content: &ResponsesMessageContent{
			ContentBlocks: []ResponsesMessageContentBlock{{
				Type:         ResponsesInputMessageContentBlockTypeText,
				Text:         &text,
				GuardContent: &GuardContent{Qualifiers: []string{"query"}},
			}},
		},
	}

	copied := DeepCopyResponsesMessage(original)
	got := copied.Content.ContentBlocks[0].GuardContent
	if got == nil {
		t.Fatal("deep copy dropped the guard marker")
	}
	if got == original.Content.ContentBlocks[0].GuardContent {
		t.Error("copy aliases the original guard marker struct")
	}
	if len(got.Qualifiers) != 1 || got.Qualifiers[0] != "query" {
		t.Fatalf("qualifiers = %v, want [query]", got.Qualifiers)
	}
	got.Qualifiers[0] = "grounding_source"
	if original.Content.ContentBlocks[0].GuardContent.Qualifiers[0] != "query" {
		t.Error("copy shares the qualifiers backing array with the original")
	}
}

// TestResponsesMessageUnmarshalReasoningWrapperSummary: Gemini-shaped histories can
// carry a reasoning item's summary under a "reasoning" wrapper
// ({"reasoning":{"summary":["..."]}}) instead of OpenAI's top-level summary. The
// decoder lifts it into ResponsesReasoning so the text survives to the provider;
// plain strings become summary_text entries, objects decode as-is.
func TestResponsesMessageUnmarshalReasoningWrapperSummary(t *testing.T) {
	t.Run("string entries", func(t *testing.T) {
		var msg ResponsesMessage
		require.NoError(t, Unmarshal([]byte(`{"type":"reasoning","id":"msg_abc123_reasoning_0","reasoning":{"summary":["thinking about this","and more"]}}`), &msg))
		require.NotNil(t, msg.ResponsesReasoning, "reasoning wrapper summary must be lifted")
		require.Len(t, msg.ResponsesReasoning.Summary, 2)
		assert.Equal(t, ResponsesReasoningContentBlockTypeSummaryText, msg.ResponsesReasoning.Summary[0].Type)
		assert.Equal(t, "thinking about this", msg.ResponsesReasoning.Summary[0].Text)
		assert.Equal(t, "and more", msg.ResponsesReasoning.Summary[1].Text)
	})

	t.Run("object entries and encrypted_content", func(t *testing.T) {
		var msg ResponsesMessage
		require.NoError(t, Unmarshal([]byte(`{"type":"reasoning","reasoning":{"summary":[{"type":"summary_text","text":"typed"},{"text":"untyped"}],"encrypted_content":"enc_123"}}`), &msg))
		require.NotNil(t, msg.ResponsesReasoning)
		require.Len(t, msg.ResponsesReasoning.Summary, 2)
		assert.Equal(t, "typed", msg.ResponsesReasoning.Summary[0].Text)
		assert.Equal(t, ResponsesReasoningContentBlockTypeSummaryText, msg.ResponsesReasoning.Summary[1].Type, "untyped entries default to summary_text")
		assert.Equal(t, "untyped", msg.ResponsesReasoning.Summary[1].Text)
		require.NotNil(t, msg.ResponsesReasoning.EncryptedContent)
		assert.Equal(t, "enc_123", *msg.ResponsesReasoning.EncryptedContent)
	})

	t.Run("top-level summary wins", func(t *testing.T) {
		var msg ResponsesMessage
		require.NoError(t, Unmarshal([]byte(`{"type":"reasoning","summary":[{"type":"summary_text","text":"native"}],"reasoning":{"summary":["ignored"]}}`), &msg))
		require.NotNil(t, msg.ResponsesReasoning)
		require.Len(t, msg.ResponsesReasoning.Summary, 1)
		assert.Equal(t, "native", msg.ResponsesReasoning.Summary[0].Text)
	})

	t.Run("non-reasoning items ignore the wrapper", func(t *testing.T) {
		var msg ResponsesMessage
		require.NoError(t, Unmarshal([]byte(`{"type":"message","role":"user","content":"hi","reasoning":{"summary":["x"]}}`), &msg))
		assert.Nil(t, msg.ResponsesReasoning)
	})
}

// An output_text history block that omits logprobs must not gain "logprobs": null on
// re-marshal (strict upstreams 400 on it), while an explicit empty array stays an array.
func TestResponsesOutputTextLogProbsNotNulled(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     string // raw logprobs JSON expected on the wire, "" = absent
	}{
		{"annotations_without_logprobs", `{"type":"output_text","text":"Previous answer.","annotations":[]}`, ""},
		{"empty_logprobs_preserved", `{"type":"output_text","text":"Previous answer.","annotations":[],"logprobs":[]}`, "[]"},
		{"populated_logprobs_preserved", `{"type":"output_text","text":"a","annotations":[],"logprobs":[{"bytes":[97],"logprob":-0.1,"token":"a","top_logprobs":[]}]}`, `[{"bytes":[97],"logprob":-0.1,"token":"a","top_logprobs":[]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var block ResponsesMessageContentBlock
			require.NoError(t, Unmarshal([]byte(tc.in), &block))
			out, err := MarshalSorted(block)
			require.NoError(t, err)
			var got map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(out, &got))
			raw, present := got["logprobs"]
			if tc.want == "" {
				assert.False(t, present, "logprobs must stay absent, got %s", out)
				return
			}
			require.True(t, present, "logprobs must be present, got %s", out)
			assert.JSONEq(t, tc.want, string(raw))
		})
	}

	// Egress still emits the empty array that OpenAI-compliant output_text carries.
	out, err := MarshalSorted(ResponsesMessageContentBlock{
		Type: ResponsesOutputMessageContentTypeText,
		Text: Ptr("hi"),
		ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{
			Annotations: []ResponsesOutputMessageContentTextAnnotation{},
			LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
		},
	})
	require.NoError(t, err)
	assert.Contains(t, string(out), `"logprobs":[]`)
}

// gjsonRaw returns the raw JSON of key, or "" when it is absent.
func gjsonRaw(payload, key string) string {
	result := gjson.Get(payload, key)
	if !result.Exists() {
		return ""
	}
	return result.Raw
}

// =============================================================================
// OpenAI shell tool (the successor to local_shell)
// =============================================================================

// TestResponsesToolShellRoundTrip covers the three environment shapes of the
// shell tool definition. Every field has to survive: OpenAI validates the
// environment union, so a dropped key either changes where commands run or 400s.
func TestResponsesToolShellRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "local",
			input: `{"type":"shell","environment":{"type":"local"}}`,
		},
		{
			name:  "local with skills",
			input: `{"type":"shell","environment":{"type":"local","skills":[{"name":"pdf","description":"Fill PDFs","path":"/skills/pdf"}]}}`,
		},
		{
			name:  "container_auto with network allowlist and domain secrets",
			input: `{"type":"shell","environment":{"type":"container_auto","file_ids":["file-1"],"memory_limit":"4g","network_policy":{"type":"allowlist","allowed_domains":["example.com"],"domain_secrets":[{"domain":"example.com","name":"API_KEY","value":"sk-test"}]}}}`,
		},
		{
			name:  "container_auto with disabled network and skills",
			input: `{"type":"shell","environment":{"type":"container_auto","network_policy":{"type":"disabled"},"skills":[{"type":"skill_reference","skill_id":"skill_123","version":"latest"},{"type":"inline","name":"csv","description":"CSV tools","source":{"type":"base64","media_type":"application/zip","data":"UEsDBA=="}}]}}`,
		},
		{
			name:  "container_reference",
			input: `{"type":"shell","environment":{"type":"container_reference","container_id":"cntr_123"}}`,
		},
		{
			name:  "allowed_callers",
			input: `{"type":"shell","allowed_callers":["direct"],"environment":{"type":"local"}}`,
		},
		{
			name:  "no environment",
			input: `{"type":"shell"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tool ResponsesTool
			require.NoError(t, Unmarshal([]byte(tt.input), &tool))
			assert.Equal(t, ResponsesToolTypeShell, tool.Type)

			encoded, err := Marshal(tool)
			require.NoError(t, err)
			assert.JSONEq(t, tt.input, string(encoded))
		})
	}
}

// TestResponsesShellCallRoundTrip locks the shell_call item. Its action carries no
// "type" discriminator, so it is probed by shape — without that it decoded as a
// computer action and the commands were lost.
func TestResponsesShellCallRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "local call",
			input: `{"action":{"commands":["ls -la"]},"call_id":"call_1","id":"shc_1","status":"in_progress","type":"shell_call"}`,
		},
		{
			name:  "limits, environment and created_by",
			input: `{"action":{"commands":["sleep 1","echo hi"],"max_output_length":2000,"timeout_ms":5000},"call_id":"call_2","created_by":"asst_1","environment":{"type":"container_reference","container_id":"cntr_1"},"id":"shc_2","status":"completed","type":"shell_call"}`,
		},
		{
			name:  "program caller",
			input: `{"action":{"commands":["pwd"]},"call_id":"call_3","caller":{"type":"program","caller_id":"call_parent"},"id":"shc_3","status":"completed","type":"shell_call"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var msg ResponsesMessage
			require.NoError(t, Unmarshal([]byte(tt.input), &msg))
			require.NotNil(t, msg.Type)
			assert.Equal(t, ResponsesMessageTypeShellCall, *msg.Type)
			require.NotNil(t, msg.ResponsesToolMessage)
			require.NotNil(t, msg.Action)
			require.NotNil(t, msg.Action.ResponsesShellToolCallAction)
			assert.NotEmpty(t, msg.Action.ResponsesShellToolCallAction.Commands)

			encoded, err := Marshal(msg)
			require.NoError(t, err)
			assert.JSONEq(t, tt.input, string(encoded))
		})
	}
}

// TestResponsesShellCallOutputRoundTrip locks the shell_call_output item, whose
// "output" is an array of {stdout, stderr, outcome} — a shape that would
// otherwise be swallowed by the content-block decode.
func TestResponsesShellCallOutputRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "exit outcome",
			input: `{"call_id":"call_1","id":"shco_1","output":[{"outcome":{"type":"exit","exit_code":0},"stderr":"","stdout":"hello\n"}],"status":"completed","type":"shell_call_output"}`,
		},
		{
			name:  "timeout outcome with max_output_length",
			input: `{"call_id":"call_2","id":"shco_2","max_output_length":1000,"output":[{"outcome":{"type":"timeout"},"stderr":"killed","stdout":""}],"status":"completed","type":"shell_call_output"}`,
		},
		{
			name:  "multiple chunks with caller and created_by",
			input: `{"call_id":"call_3","caller":{"type":"direct"},"created_by":"asst_1","id":"shco_3","output":[{"created_by":"asst_1","outcome":{"type":"exit","exit_code":0},"stderr":"","stdout":"one"},{"outcome":{"type":"exit","exit_code":1},"stderr":"boom","stdout":"two"}],"status":"completed","type":"shell_call_output"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var msg ResponsesMessage
			require.NoError(t, Unmarshal([]byte(tt.input), &msg))
			require.NotNil(t, msg.ResponsesToolMessage)
			require.NotNil(t, msg.Output)
			require.NotEmpty(t, msg.Output.ResponsesShellCallOutput)
			assert.Nil(t, msg.Output.ResponsesFunctionToolCallOutputBlocks)

			encoded, err := Marshal(msg)
			require.NoError(t, err)
			assert.JSONEq(t, tt.input, string(encoded))
		})
	}
}

// TestResponsesToolOutputArrayStillDecodesAsContentBlocks guards the shell probe:
// a function_call_output array must not be claimed by the shell variant.
func TestResponsesToolOutputArrayStillDecodesAsContentBlocks(t *testing.T) {
	var output ResponsesToolMessageOutputStruct
	require.NoError(t, Unmarshal([]byte(`[{"type":"output_text","text":"done"}]`), &output))
	assert.Nil(t, output.ResponsesShellCallOutput)
	require.Len(t, output.ResponsesFunctionToolCallOutputBlocks, 1)

	// An array whose items only look shell-ish (no outcome) is not shell output either.
	var partial ResponsesToolMessageOutputStruct
	require.NoError(t, Unmarshal([]byte(`[{"stdout":"x"}]`), &partial))
	assert.Nil(t, partial.ResponsesShellCallOutput)
}

// TestResponsesShellStreamEvents locks the five shell stream events. The
// shell_call_output_content.delta event is the only one whose `delta` is an object:
// the plain decode rejects it (which used to drop the event) and the provider falls
// back to UnmarshalResponsesStreamObjectDelta, as this test does.
func TestResponsesShellStreamEvents(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		assert func(t *testing.T, resp BifrostResponsesStreamResponse)
	}{
		{
			name:  "command added",
			input: `{"type":"response.shell_call_command.added","command":"ls -la","command_index":0,"output_index":1,"sequence_number":7}`,
			assert: func(t *testing.T, resp BifrostResponsesStreamResponse) {
				require.NotNil(t, resp.Command)
				assert.Equal(t, "ls -la", *resp.Command)
				require.NotNil(t, resp.CommandIndex)
				assert.Equal(t, 0, *resp.CommandIndex)
			},
		},
		{
			name:  "command delta keeps a string delta",
			input: `{"type":"response.shell_call_command.delta","command_index":1,"delta":"ls ","output_index":1,"sequence_number":8}`,
			assert: func(t *testing.T, resp BifrostResponsesStreamResponse) {
				require.NotNil(t, resp.Delta)
				assert.Equal(t, "ls ", *resp.Delta)
				assert.Nil(t, resp.ShellOutputDelta)
			},
		},
		{
			name:  "command done",
			input: `{"type":"response.shell_call_command.done","command":"ls -la","command_index":1,"output_index":1,"sequence_number":9}`,
			assert: func(t *testing.T, resp BifrostResponsesStreamResponse) {
				require.NotNil(t, resp.Command)
				assert.Equal(t, "ls -la", *resp.Command)
			},
		},
		{
			name:  "output content delta carries an object delta",
			input: `{"type":"response.shell_call_output_content.delta","command_index":0,"delta":{"stdout":"hello"},"item_id":"shco_1","output_index":1,"sequence_number":10}`,
			assert: func(t *testing.T, resp BifrostResponsesStreamResponse) {
				assert.Nil(t, resp.Delta)
				require.NotNil(t, resp.ShellOutputDelta)
				require.NotNil(t, resp.ShellOutputDelta.Stdout)
				assert.Equal(t, "hello", *resp.ShellOutputDelta.Stdout)
			},
		},
		{
			name:  "output content done",
			input: `{"type":"response.shell_call_output_content.done","command_index":0,"item_id":"shco_1","output":[{"outcome":{"type":"exit","exit_code":0},"stderr":"","stdout":"hello"}],"output_index":1,"sequence_number":11}`,
			assert: func(t *testing.T, resp BifrostResponsesStreamResponse) {
				require.Len(t, resp.Output, 1)
				assert.Equal(t, "hello", resp.Output[0].Stdout)
				require.NotNil(t, resp.Output[0].Outcome.ExitCode)
				assert.Equal(t, 0, *resp.Output[0].Outcome.ExitCode)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp BifrostResponsesStreamResponse
			if err := Unmarshal([]byte(tt.input), &resp); err != nil {
				resp = BifrostResponsesStreamResponse{}
				require.NoError(t, UnmarshalResponsesStreamObjectDelta([]byte(tt.input), &resp))
			}
			tt.assert(t, resp)

			// The /openai route re-emits the event through WithDefaults.
			encoded, err := Marshal(resp.WithDefaults())
			require.NoError(t, err)
			for _, key := range []string{"command", "command_index", "delta", "output"} {
				expected := gjsonRaw(tt.input, key)
				if expected == "" {
					continue
				}
				assert.JSONEq(t, expected, gjsonRaw(string(encoded), key), "field %q", key)
			}
		})
	}
}

// TestUnmarshalResponsesStreamObjectDeltaRejectsStringDelta keeps the fallback from
// claiming ordinary events: only an object `delta` belongs to it.
func TestUnmarshalResponsesStreamObjectDeltaRejectsStringDelta(t *testing.T) {
	var resp BifrostResponsesStreamResponse
	err := UnmarshalResponsesStreamObjectDelta([]byte(`{"type":"response.output_text.delta","delta":"hi"}`), &resp)
	require.Error(t, err)
	assert.Nil(t, resp.ShellOutputDelta)
}

// TestShellCallOutputText renders the chunks the way summaries and Anthropic see them.
func TestShellCallOutputText(t *testing.T) {
	text := ShellCallOutputText([]ResponsesShellCallOutputContent{
		{Stdout: "one", Stderr: ""},
		{Stdout: "", Stderr: "boom"},
	})
	assert.Equal(t, "one\nboom", text)
	assert.Equal(t, "", ShellCallOutputText(nil))
}

// TestResponsesApplyPatchCallRoundTrip locks the apply_patch items. OpenAI requires
// `operation` on a replayed call — without it the turn is rejected with
// "Missing required parameter: 'input[1].operation'".
func TestResponsesApplyPatchCallRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "create_file",
			input: `{"call_id":"call_1","id":"apc_1","operation":{"type":"create_file","path":"hello.txt","diff":"+hi\n"},"status":"completed","type":"apply_patch_call"}`,
		},
		{
			name:  "update_file",
			input: `{"call_id":"call_2","id":"apc_2","operation":{"type":"update_file","path":"main.go","diff":"@@\n-old\n+new\n"},"status":"in_progress","type":"apply_patch_call"}`,
		},
		{
			name:  "delete_file carries no diff",
			input: `{"call_id":"call_3","id":"apc_3","operation":{"type":"delete_file","path":"stale.txt"},"status":"completed","type":"apply_patch_call"}`,
		},
		{
			name:  "caller and created_by",
			input: `{"call_id":"call_4","caller":{"type":"program","caller_id":"call_parent"},"created_by":"asst_1","id":"apc_4","operation":{"type":"create_file","path":"a.txt","diff":"+a\n"},"status":"completed","type":"apply_patch_call"}`,
		},
		{
			name:  "output item",
			input: `{"call_id":"call_1","id":"apco_1","output":"done","status":"completed","type":"apply_patch_call_output"}`,
		},
		{
			name:  "failed output item",
			input: `{"call_id":"call_2","id":"apco_2","status":"failed","type":"apply_patch_call_output"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var msg ResponsesMessage
			require.NoError(t, Unmarshal([]byte(tt.input), &msg))
			require.NotNil(t, msg.Type)
			require.NotNil(t, msg.ResponsesToolMessage)

			encoded, err := Marshal(msg)
			require.NoError(t, err)
			assert.JSONEq(t, tt.input, string(encoded))
		})
	}
}

// TestDeepCopyResponsesMessageCopiesApplyPatchOperation keeps the copy from sharing
// the operation pointers with the original.
func TestDeepCopyResponsesMessageCopiesApplyPatchOperation(t *testing.T) {
	original := ResponsesMessage{
		Type: Ptr(ResponsesMessageTypeApplyPatchCall),
		ResponsesToolMessage: &ResponsesToolMessage{
			CallID: Ptr("call_1"),
			ResponsesApplyPatchCall: &ResponsesApplyPatchCall{
				Operation: &ResponsesApplyPatchOperation{Type: "create_file", Path: "hello.txt", Diff: Ptr("+hi\n")},
			},
		},
	}

	copied := DeepCopyResponsesMessage(original)
	require.NotNil(t, copied.ResponsesToolMessage)
	require.NotNil(t, copied.ResponsesApplyPatchCall)
	operation := copied.ResponsesApplyPatchCall.Operation
	require.NotNil(t, operation)
	assert.Equal(t, "hello.txt", operation.Path)
	require.NotNil(t, operation.Diff)
	assert.Equal(t, "+hi\n", *operation.Diff)

	*original.ResponsesApplyPatchCall.Operation.Diff = "mutated"
	original.ResponsesApplyPatchCall.Operation.Path = "mutated"
	assert.Equal(t, "+hi\n", *copied.ResponsesApplyPatchCall.Operation.Diff)
	assert.Equal(t, "hello.txt", copied.ResponsesApplyPatchCall.Operation.Path)
}

// TestResponsesApplyPatchStreamEvents keeps the assembled patch on the done event:
// the diff deltas are ordinary string deltas, but `diff` had no field to land in.
func TestResponsesApplyPatchStreamEvents(t *testing.T) {
	deltaEvent := `{"type":"response.apply_patch_call_operation_diff.delta","delta":"+hello","item_id":"apc_1","output_index":0,"sequence_number":3}`
	doneEvent := `{"type":"response.apply_patch_call_operation_diff.done","diff":"+hello\n","item_id":"apc_1","output_index":0,"sequence_number":4}`

	var delta BifrostResponsesStreamResponse
	require.NoError(t, Unmarshal([]byte(deltaEvent), &delta))
	require.NotNil(t, delta.Delta)
	assert.Equal(t, "+hello", *delta.Delta)
	assert.Nil(t, delta.Diff)

	var done BifrostResponsesStreamResponse
	require.NoError(t, Unmarshal([]byte(doneEvent), &done))
	require.NotNil(t, done.Diff)
	assert.Equal(t, "+hello\n", *done.Diff)

	// The /openai route re-emits through WithDefaults.
	encoded, err := Marshal(done.WithDefaults())
	require.NoError(t, err)
	assert.Equal(t, `"+hello\n"`, gjsonRaw(string(encoded), "diff"))
}

// Newer models batch computer actions into an `actions` array instead of the
// singular `action`. The struct modelled only the older shape, so sonic dropped
// the field on decode and the client got a computer_call carrying a call_id and
// no instruction — the computer-use loop then stalls with nothing to execute.
func TestResponsesComputerCallActionsRoundTrip(t *testing.T) {
	// Verbatim from a gpt-6.1-sol response.
	raw := `{
		"id": "cu_0e484435a8b2b325016abc86cc097487d1b9f516c6993c742c",
		"type": "computer_call",
		"status": "completed",
		"actions": [{"type": "screenshot"}],
		"call_id": "call_CCgSejtyJvG8dUQdFqgr0Fpu"
	}`

	var msg ResponsesMessage
	if err := Unmarshal([]byte(raw), &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if msg.ResponsesToolMessage == nil {
		t.Fatalf("computer tool call not decoded: %+v", msg)
	}

	// Asserted through the re-marshalled wire bytes rather than the typed field:
	// what the client actually receives is the JSON, and this keeps the test
	// meaningful (a failing assertion, not a compile error) against a build that
	// does not model the field at all.
	out, err := Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	actions := gjson.GetBytes(out, "actions")
	if !actions.IsArray() || len(actions.Array()) != 1 {
		t.Fatalf("actions not carried through: %s", out)
	}
	if got := actions.Array()[0].Get("type").String(); got != "screenshot" {
		t.Fatalf("actions[0].type = %q, want screenshot: %s", got, out)
	}
	// The call_id must still be there alongside it.
	if got := gjson.GetBytes(out, "call_id").String(); got != "call_CCgSejtyJvG8dUQdFqgr0Fpu" {
		t.Fatalf("call_id = %q: %s", got, out)
	}

	// The singular `action` must not be invented where the wire had none.
	if msg.ResponsesToolMessage.Action != nil {
		t.Fatalf("singular action = %+v, want nil", msg.ResponsesToolMessage.Action)
	}
	if strings.Contains(string(out), `"action":`) {
		t.Fatalf("singular action emitted where none existed: %s", out)
	}
}

// The older singular shape still has to work unchanged.
func TestResponsesComputerCallSingularActionStillWorks(t *testing.T) {
	raw := `{
		"id": "cu_1",
		"type": "computer_call",
		"status": "completed",
		"action": {"type": "screenshot"},
		"call_id": "call_1"
	}`

	var msg ResponsesMessage
	if err := Unmarshal([]byte(raw), &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.Action == nil ||
		msg.ResponsesToolMessage.Action.ResponsesComputerToolCallAction == nil {
		t.Fatalf("singular action not decoded: %+v", msg.ResponsesToolMessage)
	}
	if got := msg.ResponsesToolMessage.Action.ResponsesComputerToolCallAction.Type; got != "screenshot" {
		t.Fatalf("action type = %q, want screenshot", got)
	}
}

// TestDeepCopyResponsesMessagePreservesToolChanges: cache-breakpoint injection copies the whole
// message, so a tool_addition / tool_removal block must keep its tool target (and a compaction
// block its tool_changes) through DeepCopyResponsesMessage, without sharing pointers.
func TestDeepCopyResponsesMessagePreservesToolChanges(t *testing.T) {
	def := &ResponsesTool{Type: ResponsesToolTypeFunction, Name: Ptr("get_weather"), ResponsesToolFunction: &ResponsesToolFunction{}}
	msg := ResponsesMessage{
		Role: Ptr(ResponsesInputMessageRoleSystem),
		Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
			{Type: ResponsesInputMessageContentBlockTypeToolAddition, ToolChange: &ResponsesToolChangeTarget{Type: ResponsesToolChangeTargetTypeToolDefinition, Definition: def}},
			{Type: ResponsesInputMessageContentBlockTypeToolRemoval, ToolChange: &ResponsesToolChangeTarget{Type: ResponsesToolChangeTargetTypeToolReference, Name: Ptr("echo")}},
			{Type: ResponsesInputMessageContentBlockTypeText, Text: Ptr("Weather lookups are disabled.")},
			{Type: ResponsesOutputMessageContentTypeCompaction, ResponsesOutputMessageContentCompaction: &ResponsesOutputMessageContentCompaction{
				Summary:     "summary",
				ToolChanges: []ResponsesMessageContentBlock{{Type: ResponsesInputMessageContentBlockTypeToolRemoval, ToolChange: &ResponsesToolChangeTarget{Type: ResponsesToolChangeTargetTypeToolReference, Name: Ptr("echo")}}},
			}},
		}},
	}
	copied := DeepCopyResponsesMessage(msg)
	blocks := copied.Content.ContentBlocks
	if blocks[0].ToolChange == nil || blocks[0].ToolChange.Type != ResponsesToolChangeTargetTypeToolDefinition {
		t.Fatalf("tool_addition lost its tool target on copy: %+v", blocks[0])
	}
	if blocks[0].ToolChange == msg.Content.ContentBlocks[0].ToolChange {
		t.Errorf("tool_addition target pointer shared with the original")
	}
	if blocks[0].ToolChange.Definition == nil || blocks[0].ToolChange.Definition.Name == nil || *blocks[0].ToolChange.Definition.Name != "get_weather" {
		t.Errorf("tool_addition definition not copied: %+v", blocks[0].ToolChange)
	}
	if blocks[1].ToolChange == nil || blocks[1].ToolChange.Name == nil || *blocks[1].ToolChange.Name != "echo" {
		t.Fatalf("tool_removal lost its tool reference on copy: %+v", blocks[1])
	}
	cmp := blocks[3].ResponsesOutputMessageContentCompaction
	if cmp == nil || len(cmp.ToolChanges) != 1 || cmp.ToolChanges[0].ToolChange == nil {
		t.Fatalf("compaction tool_changes lost on copy: %+v", cmp)
	}
}

// server_label sat on two embedded structs (ResponsesMCPListTools and
// ResponsesMCPToolCall) at the same depth, so encoding/json and sonic treated it
// as ambiguous and dropped it both ways; replaying an mcp_list_tools or mcp_call
// item then reached OpenAI without server_label and 400ed.
func TestResponsesMCPItemsKeepServerLabel(t *testing.T) {
	items := []string{
		`{"type":"mcp_list_tools","id":"mcpl_1","server_label":"deepwiki","tools":[{"name":"ask","input_schema":{"type":"object"}}]}`,
		`{"type":"mcp_call","id":"mcp_1","server_label":"deepwiki","name":"ask","arguments":"{}","output":"ok"}`,
		`{"type":"mcp_approval_request","id":"mcpr_1","server_label":"deepwiki","name":"ask","arguments":"{}"}`,
	}
	for _, raw := range items {
		t.Run(gjson.Get(raw, "type").String(), func(t *testing.T) {
			for name, roundTrip := range map[string]func([]byte, *ResponsesMessage) ([]byte, error){
				"sonic": func(b []byte, m *ResponsesMessage) ([]byte, error) {
					if err := Unmarshal(b, m); err != nil {
						return nil, err
					}
					return Marshal(m)
				},
				"encoding/json": func(b []byte, m *ResponsesMessage) ([]byte, error) {
					if err := json.Unmarshal(b, m); err != nil {
						return nil, err
					}
					return json.Marshal(m)
				},
			} {
				var msg ResponsesMessage
				out, err := roundTrip([]byte(raw), &msg)
				require.NoError(t, err, name)
				assert.Equal(t, "deepwiki", gjson.GetBytes(out, "server_label").String(), "%s dropped server_label: %s", name, out)
			}
		})
	}

	// Built in Go (no decode), the label must still reach the wire exactly once.
	msg := ResponsesMessage{
		Type:                 Ptr(ResponsesMessageTypeMCPListTools),
		ResponsesToolMessage: &ResponsesToolMessage{ServerLabel: Ptr("deepwiki"), ResponsesMCPListTools: &ResponsesMCPListTools{}},
	}
	out, err := Marshal(msg)
	require.NoError(t, err)
	assert.Equal(t, "deepwiki", gjson.GetBytes(out, "server_label").String(), string(out))
}

// TestResponsesStreamEventOmitsEmptyNestedExtraFields pins that a lifecycle event's wrapped
// response, whose ExtraFields nothing fills, serializes no extra_fields, while a filled one
// (a unary response) still does.
func TestResponsesStreamEventOmitsEmptyNestedExtraFields(t *testing.T) {
	event := BifrostResponsesStreamResponse{
		Type:        ResponsesStreamResponseTypeCreated,
		Response:    &BifrostResponsesResponse{ID: new("resp_1"), Model: "gpt-4o"},
		ExtraFields: BifrostResponseExtraFields{RequestType: ResponsesStreamRequest, Provider: OpenAI},
	}
	encoded, err := MarshalSorted(event)
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(encoded, "response.extra_fields").Exists(), "nested extra_fields leaked: %s", encoded)
	assert.Equal(t, "openai", gjson.GetBytes(encoded, "extra_fields.provider").String(), "top-level extra_fields must stay: %s", encoded)

	unary, err := MarshalSorted(BifrostResponsesResponse{ID: new("resp_1"), ExtraFields: BifrostResponseExtraFields{RequestType: ResponsesRequest}})
	require.NoError(t, err)
	assert.Equal(t, "responses", gjson.GetBytes(unary, "extra_fields.request_type").String(), "a filled extra_fields must stay: %s", unary)
}

func TestToolUsageContainerSessions(t *testing.T) {
	a := &ToolUsage{ContainerSessions: map[string]int{"1g": 1}}
	sum := a.Add(&ToolUsage{ContainerSessions: map[string]int{"1g": 1, "4g": 2}})
	assert.Equal(t, map[string]int{"1g": 2, "4g": 2}, sum.ContainerSessions)
	assert.Equal(t, map[string]int{"1g": 1}, a.ContainerSessions, "Add must not change its receiver")

	c := a.DeepCopy()
	c.ContainerSessions["1g"] = 9
	assert.Equal(t, 1, a.ContainerSessions["1g"], "DeepCopy must own its map")

	assert.Equal(t, "container", ContainerPricingModel(ContainerTierDefault))
	assert.Equal(t, "container-4g", ContainerPricingModel("4g"))
}

// Derived counts stay internal: a response that only has them sends no tool_usage at all.
func TestResponsesMarshalOmitsDerivedToolUsage(t *testing.T) {
	resp := BifrostResponsesResponse{Usage: &ResponsesResponseUsage{ToolUsage: &ToolUsage{ContainerSessions: map[string]int{"1g": 1}}}}
	wire, err := Marshal(resp)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), "tool_usage")
	assert.Equal(t, 1, resp.Usage.ToolUsage.ContainerSessions["1g"], "marshal must not change the caller's usage")

	resp.Usage.ToolUsage.WebSearch = &WebSearchToolUsage{NumRequests: 2}
	wire, err = Marshal(resp)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"tool_usage":{"web_search":{"num_requests":2}}`)
}

func TestToolUsageImageGen(t *testing.T) {
	one := func() *ToolUsage {
		return &ToolUsage{
			ImageGenModel: "gpt-image-2",
			ImageGen: &ImageGenToolUsage{
				InputTokens: 1, OutputTokens: 2, TotalTokens: 3,
				InputTokensDetails:  &ImageGenTokenDetails{TextTokens: 1},
				OutputTokensDetails: &ImageGenTokenDetails{ImageTokens: 2},
			},
		}
	}
	sum := one().Add(one())
	assert.Equal(t, 6, sum.ImageGen.TotalTokens)
	assert.Equal(t, 4, sum.ImageGen.OutputTokensDetails.ImageTokens)
	assert.Equal(t, "gpt-image-2", sum.ImageGenModel)

	a := one()
	c := a.DeepCopy()
	c.ImageGen.OutputTokensDetails.ImageTokens = 9
	assert.Equal(t, 2, a.ImageGen.OutputTokensDetails.ImageTokens, "DeepCopy must own its details")

	assert.False(t, (&ImageGenToolUsage{}).HasTokens())
	var none *ImageGenToolUsage
	assert.False(t, none.HasTokens())
}

// OpenAI's zero-count image_gen block survives, as it did not before, and the derived model stays internal.
func TestResponsesToolUsageImageGenRoundTrip(t *testing.T) {
	in := `{"id":"r","object":"response","created_at":1,"output":[],"tools":[],"tool_usage":{"image_gen":{"input_tokens":0,"input_tokens_details":{"image_tokens":0,"text_tokens":0},"output_tokens":0,"output_tokens_details":{"image_tokens":0,"text_tokens":0},"total_tokens":0},"web_search":{"num_requests":0}},"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
	var resp BifrostResponsesResponse
	require.NoError(t, Unmarshal([]byte(in), &resp))
	resp.Usage.ToolUsage.ImageGenModel = "gpt-image-2"
	wire, err := Marshal(resp)
	require.NoError(t, err)
	var out struct {
		ToolUsage json.RawMessage `json:"tool_usage"`
	}
	require.NoError(t, Unmarshal(wire, &out))
	assert.JSONEq(t, `{"image_gen":{"input_tokens":0,"input_tokens_details":{"image_tokens":0,"text_tokens":0},"output_tokens":0,"output_tokens_details":{"image_tokens":0,"text_tokens":0},"total_tokens":0},"web_search":{"num_requests":0}}`, string(out.ToolUsage))
}

// Chat usage never carried OpenAI's all-zero image_gen block, on the final response or the terminal stream event.
func TestResponsesToChatDropsZeroImageGen(t *testing.T) {
	zero := &ImageGenToolUsage{}
	generated := &ImageGenToolUsage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3}
	cases := []struct {
		name string
		in   *ToolUsage
		want *ToolUsage
	}{
		{"only a zero block sends no tool_usage", &ToolUsage{ImageGen: zero}, nil},
		{"web search stays", &ToolUsage{ImageGen: zero, WebSearch: &WebSearchToolUsage{NumRequests: 2}}, &ToolUsage{WebSearch: &WebSearchToolUsage{NumRequests: 2}}},
		{"container sessions stay", &ToolUsage{ImageGen: zero, ContainerSessions: map[string]int{"default": 1}}, &ToolUsage{ContainerSessions: map[string]int{"default": 1}}},
		{"generated images stay, pricing reads them", &ToolUsage{ImageGen: generated}, &ToolUsage{ImageGen: generated}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &BifrostResponsesResponse{Usage: &ResponsesResponseUsage{TotalTokens: 1, ToolUsage: tc.in}}
			assert.Equal(t, tc.want, resp.ToBifrostChatResponse().Usage.ToolUsage)

			event := &BifrostResponsesStreamResponse{Type: ResponsesStreamResponseTypeCompleted, Response: resp}
			assert.Equal(t, tc.want, event.ToBifrostChatResponse().Usage.ToolUsage)

			assert.NotNil(t, resp.Usage.ToolUsage.ImageGen, "conversion must not change the Responses usage")
		})
	}
}

// A provider's odd image_gen block only loses the image charge. It must not fail a response that is otherwise fine.
func TestToolUsageToleratesMalformedImageGen(t *testing.T) {
	for _, bad := range []string{`{"input_tokens":1.5}`, `{"input_tokens":"3"}`, `3`, `"x"`, `[]`, `null`} {
		t.Run(bad, func(t *testing.T) {
			body := `{"id":"r","created_at":1,"output":[],"usage":{"input_tokens":1},"tool_usage":{"image_gen":` + bad + `,"web_search":{"num_requests":2},"container_sessions":{"1g":1},"image_gen_model":"gpt-image-2"}}`
			var resp BifrostResponsesResponse
			require.NoError(t, Unmarshal([]byte(body), &resp))
			assert.Nil(t, resp.ToolUsage.ImageGen)
			assert.Equal(t, 2, resp.ToolUsage.WebSearch.NumRequests, "other tool_usage fields must survive")
			assert.Equal(t, 1, resp.ToolUsage.ContainerSessions["1g"])
			assert.Equal(t, "gpt-image-2", resp.ToolUsage.ImageGenModel)
		})
	}

	var usage ToolUsage
	require.NoError(t, Unmarshal([]byte(`{"image_gen":{"input_tokens":5,"output_tokens":6,"total_tokens":11}}`), &usage))
	assert.Equal(t, 11, usage.ImageGen.TotalTokens, "a well-formed block still decodes")

	require.Error(t, Unmarshal([]byte(`{"web_search":3}`), &usage), "only image_gen is tolerant")
}

func BenchmarkToolUsageUnmarshal(b *testing.B) {
	body := []byte(`{"image_gen":{"input_tokens":0,"input_tokens_details":{"image_tokens":0,"text_tokens":0},"output_tokens":0,"output_tokens_details":{"image_tokens":0,"text_tokens":0},"total_tokens":0},"web_search":{"num_requests":0}}`)
	b.ReportAllocs()
	for b.Loop() {
		var usage ToolUsage
		if err := Unmarshal(body, &usage); err != nil {
			b.Fatal(err)
		}
	}
}

func TestResponsesMessageMarshalSummaryOnlyOnReasoningItems(t *testing.T) {
	tests := []struct {
		name        string
		item        string
		wantSummary string
	}{
		{name: "function_call with encrypted_content omits summary", item: `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"spawn_agent","namespace":"collaboration","arguments":"{}","summary":null,"encrypted_content":"gAAAA"}`},
		{name: "message with encrypted_content omits summary", item: `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}],"summary":null,"encrypted_content":"gAAAA"}`},
		{name: "reasoning item keeps an empty summary", item: `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAAA"}`, wantSummary: `[]`},
		{name: "reasoning item keeps summary text", item: `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"t"}]}`, wantSummary: `[{"type":"summary_text","text":"t"}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var msg ResponsesMessage
			require.NoError(t, Unmarshal([]byte(tt.item), &msg))
			out, err := Marshal(msg)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, Unmarshal(out, &fields))
			if strings.Contains(tt.item, "encrypted_content") {
				require.JSONEq(t, `"gAAAA"`, string(fields["encrypted_content"]), "encrypted_content must survive: %s", out)
			}
			if tt.wantSummary == "" {
				require.NotContains(t, fields, "summary", "OpenAI rejects summary on a non-reasoning item: %s", out)
				return
			}
			require.JSONEq(t, tt.wantSummary, string(fields["summary"]), "%s", out)
		})
	}
}

// TestBifrostResponsesResponse_AccessProgramsRoundTrip pins OpenAI's
// access_programs echo (Daybreak): it must survive decode, WithDefaults (the
// /openai integration's shaping) and encode, so a client can see which cyber
// program served the request. A response without it must not grow the key.
func TestBifrostResponsesResponse_AccessProgramsRoundTrip(t *testing.T) {
	raw := []byte(`{"id":"resp_1","object":"response","created_at":1,"model":"gpt-6.1-sol","status":"completed","output":[],"access_programs":{"cyber":"daybreak_blue"}}`)

	var resp BifrostResponsesResponse
	if err := Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for name, r := range map[string]*BifrostResponsesResponse{"decoded": &resp, "WithDefaults": resp.WithDefaults()} {
		encoded, err := MarshalSorted(r)
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		if !strings.Contains(string(encoded), `"access_programs":{"cyber":"daybreak_blue"}`) {
			t.Errorf("%s: access_programs lost: %s", name, encoded)
		}
	}

	var plain BifrostResponsesResponse
	if err := Unmarshal([]byte(`{"id":"resp_2","object":"response","created_at":1,"model":"gpt-6.1-sol","output":[],"access_programs":null}`), &plain); err != nil {
		t.Fatalf("unmarshal plain: %v", err)
	}
	encoded, err := MarshalSorted(plain.WithDefaults())
	if err != nil {
		t.Fatalf("marshal plain: %v", err)
	}
	if strings.Contains(string(encoded), `access_programs`) {
		t.Errorf("implicit standard (null) must not emit access_programs: %s", encoded)
	}
}

// TestAccessPrograms_PreservesUnknownMembers pins that access_programs members
// Bifrost does not model reach OpenAI as sent. Dropping them turned a typo such
// as {"cyebr":"daybreak_red"} into {}, which OpenAI serves under the model's
// default program with no error; forwarded, OpenAI rejects it with a 400. A
// non-string cyber (null) is forwarded verbatim for the same reason.
func TestAccessPrograms_PreservesUnknownMembers(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"typo member", `{"access_programs":{"cyebr":"daybreak_red"}}`, `{"access_programs":{"cyebr":"daybreak_red"}}`},
		{"known plus future member", `{"access_programs":{"cyber":"daybreak_blue","bio":"standard"}}`, `{"access_programs":{"bio":"standard","cyber":"daybreak_blue"}}`},
		{"null cyber", `{"access_programs":{"cyber":null}}`, `{"access_programs":{"cyber":null}}`},
		{"known only", `{"access_programs":{"cyber":"standard"}}`, `{"access_programs":{"cyber":"standard"}}`},
		{"empty object", `{"access_programs":{}}`, `{"access_programs":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var params ResponsesParameters
			if err := Unmarshal([]byte(tc.in), &params); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			out, err := MarshalSorted(params)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(out) != tc.want {
				t.Errorf("access_programs = %s, want %s", out, tc.want)
			}
		})
	}
}

// BenchmarkDeepCopyResponsesMessage measures copying a message with a file block, without and with
// video_metadata, and a function call, without and with encrypted_function_args, as retries and fallbacks do.
func BenchmarkDeepCopyResponsesMessage(b *testing.B) {
	build := func(vm *VideoMetadata) ResponsesMessage {
		fileURL := "https://example.com/clip.mp4"
		return ResponsesMessage{
			Type: new(ResponsesMessageTypeMessage),
			Role: new(ResponsesInputMessageRoleUser),
			Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{
				Type:                                  ResponsesInputMessageContentBlockTypeFile,
				ResponsesInputMessageContentBlockFile: &ResponsesInputMessageContentBlockFile{FileURL: &fileURL},
				VideoMetadata:                         vm,
			}}},
		}
	}
	call := func(encryptedArgs *[]string) ResponsesMessage {
		return ResponsesMessage{
			Type: new(ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &ResponsesToolMessage{
				CallID: new("call_1"), Name: new("spawn_agent"), Namespace: new("collaboration"),
				Arguments: new(`{"message":"Fix the login test"}`), EncryptedFunctionArgs: encryptedArgs,
			},
		}
	}
	for _, c := range []struct {
		name string
		msg  ResponsesMessage
	}{
		{"file_block", build(nil)},
		{"video_metadata", build(&VideoMetadata{FPS: new(2.0), StartOffset: new("2s"), EndOffset: new("12s")})},
		{"function_call", call(nil)},
		{"function_call_plaintext_args", call(new([]string{}))},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = DeepCopyResponsesMessage(c.msg)
			}
		})
	}
}

// TestResponsesFlatInputAudioRoundTrip pins the flat input_audio shape gpt-6.3-astra takes
// (audio_url, raw PCM format, bare file_id) through decode and encode, beside the nested shape.
func TestResponsesFlatInputAudioRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		body string
		flat bool
	}{
		{"audio_url data URL", `{"type":"input_audio","audio_url":"data:audio/mpeg;base64,SUQz"}`, true},
		{"raw pcm with sample rate", `{"type":"input_audio","audio_url":"data:audio/pcm;base64,AAAA","format":{"type":"audio/pcm","sample_rate":24000}}`, true},
		{"uploaded file", `{"type":"input_audio","file_id":"file-abc123"}`, true},
		{"nested object", `{"type":"input_audio","input_audio":{"format":"wav","data":"UklGRg=="}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var block ResponsesMessageContentBlock
			require.NoError(t, json.Unmarshal([]byte(tc.body), &block))
			assert.Equal(t, tc.flat, block.HasFlatAudio())
			out, err := json.Marshal(block)
			require.NoError(t, err)
			assert.JSONEq(t, tc.body, string(out))
		})
	}
}

func TestResponsesInlineAudio(t *testing.T) {
	cases := []struct {
		name       string
		block      ResponsesMessageContentBlock
		wantData   string
		wantFormat string
		wantOK     bool
	}{
		{"nested object", ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeAudio, Audio: &ResponsesInputMessageContentBlockAudio{Format: "wav", Data: "UklGRg=="}}, "UklGRg==", "wav", true},
		{"audio_url mpeg", ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeAudio, AudioURL: Ptr("data:audio/mpeg;base64,SUQz")}, "SUQz", "mp3", true},
		{"audio_url x-wav", ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeAudio, AudioURL: Ptr("data:audio/x-wav;base64,UklGRg==")}, "UklGRg==", "wav", true},
		{"audio_url ogg keeps subtype", ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeAudio, AudioURL: Ptr("data:audio/ogg;base64,T2dn")}, "T2dn", "ogg", true},
		{"file_id only", ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeAudio, FileID: Ptr("file-abc123")}, "", "", false},
		{"https audio_url", ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeAudio, AudioURL: Ptr("https://example.com/a.wav")}, "", "", false},
		{"non-audio data URL", ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeAudio, AudioURL: Ptr("data:image/png;base64,AAAA")}, "", "", false},
		{"raw pcm with format", ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeAudio, AudioURL: Ptr("data:audio/pcm;base64,AAAA"), AudioFormat: &ResponsesInputAudioFormat{Type: "audio/pcm", SampleRate: Ptr(24000)}}, "", "", false},
		{"raw pcm data URL without format", ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeAudio, AudioURL: Ptr("data:audio/pcm;base64,AAAA")}, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, format, ok := tc.block.InlineAudio()
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantData, data)
			assert.Equal(t, tc.wantFormat, format)
		})
	}
}

func TestDeepCopyResponsesMessageCopiesFlatAudio(t *testing.T) {
	original := ResponsesMessage{
		Type: Ptr(ResponsesMessageTypeMessage),
		Role: Ptr(ResponsesInputMessageRoleUser),
		Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{
			Type:        ResponsesInputMessageContentBlockTypeAudio,
			AudioURL:    Ptr("data:audio/pcm;base64,AAAA"),
			AudioFormat: &ResponsesInputAudioFormat{Type: "audio/pcm", SampleRate: Ptr(24000)},
		}}},
	}
	copied := DeepCopyResponsesMessage(original)
	got := copied.Content.ContentBlocks[0]
	src := original.Content.ContentBlocks[0]
	require.NotNil(t, got.AudioURL)
	require.NotNil(t, got.AudioFormat)
	require.NotNil(t, got.AudioFormat.SampleRate)
	assert.Equal(t, *src.AudioURL, *got.AudioURL)
	assert.Equal(t, 24000, *got.AudioFormat.SampleRate)
	assert.NotSame(t, src.AudioURL, got.AudioURL)
	assert.NotSame(t, src.AudioFormat, got.AudioFormat)
	assert.NotSame(t, src.AudioFormat.SampleRate, got.AudioFormat.SampleRate)
}

// TestResponsesVideoReadWireShapes pins OpenAI's video_read surface through decode and encode:
// the tool keeps its execution mode, input_video_reference keeps file_id/video_id/execution, and
// the three video_read items round-trip byte for byte with call_id and execution surfaced.
func TestResponsesVideoReadWireShapes(t *testing.T) {
	t.Run("tool", func(t *testing.T) {
		for _, body := range []string{`{"type":"video_read","execution":"server"}`, `{"type":"video_read","execution":"client"}`} {
			var tool ResponsesTool
			require.NoError(t, json.Unmarshal([]byte(body), &tool))
			require.Equal(t, ResponsesToolTypeVideoRead, tool.Type)
			require.NotNil(t, tool.ResponsesToolVideoRead)
			out, err := json.Marshal(tool)
			require.NoError(t, err)
			assert.JSONEq(t, body, string(out))
		}
	})
	t.Run("input_video_reference", func(t *testing.T) {
		for _, body := range []string{
			`{"type":"input_video_reference","execution":"server","file_id":"file-abc"}`,
			`{"type":"input_video_reference","execution":"client","video_id":"vid_1"}`,
		} {
			var block ResponsesMessageContentBlock
			require.NoError(t, json.Unmarshal([]byte(body), &block))
			assert.Equal(t, ResponsesInputMessageContentBlockTypeVideoReference, block.Type)
			out, err := json.Marshal(block)
			require.NoError(t, err)
			assert.JSONEq(t, body, string(out))
		}
	})
	t.Run("items", func(t *testing.T) {
		for _, body := range []string{
			`{"type":"video_read_call","id":"vr_1","call_id":"call_1","execution":"client","status":"completed","video_id":"vid_1","start_seconds":0,"end_seconds":4.5,"modalities":["frames","audio"],"frames":{"fps":2,"size":512,"crop":{"x":0,"y":0,"width":1,"height":1}},"compression":"jpeg"}`,
			`{"type":"video_read_call_output","call_id":"call_1","execution":"client","status":"completed","output":{"frames":[{"timestamp_seconds":0,"image_url":"data:image/jpeg;base64,AAAA"}],"audio":{"start_seconds":0,"audio_url":"data:audio/wav;base64,UklGRg=="}}}`,
			`{"type":"video_metadata_call","id":"vm_1","call_id":"call_1","execution":"server","status":"completed","file_id":"file-abc"}`,
			`{"type":"video_metadata_call","id":"vm_2","call_id":"call_1","execution":"client","status":"completed","video_id":"vid_1"}`,
			`{"type":"video_metadata_call_output","call_id":"call_1","execution":"client","output":{"duration_seconds":12.5,"width":1920,"height":1080,"source_fps":30,"has_audio":true}}`,
		} {
			var msg ResponsesMessage
			require.NoError(t, json.Unmarshal([]byte(body), &msg))
			require.True(t, msg.IsVerbatimItem())
			require.NotNil(t, msg.ResponsesToolMessage)
			assert.Equal(t, "call_1", *msg.CallID)
			assert.Equal(t, gjson.Get(body, "execution").String(), *msg.Execution)
			out, err := json.Marshal(msg)
			require.NoError(t, err)
			assert.Equal(t, body, string(out))
		}
	})
}

func TestResponsesMessageWithoutVideoReadMedia(t *testing.T) {
	const body = `{"type":"video_read_call_output","call_id":"call_1","execution":"client","status":"completed","output":{"frames":[{"timestamp_seconds":0,"image_url":"data:image/jpeg;base64,AAAA"},{"timestamp_seconds":0.5,"image_url":"data:image/jpeg;base64,BBBBBB"}],"audio":{"start_seconds":0,"audio_url":"data:audio/wav;base64,UklGRg=="}}}`
	var msg ResponsesMessage
	require.NoError(t, json.Unmarshal([]byte(body), &msg))

	stripped, changed := msg.WithoutVideoReadMedia()
	require.True(t, changed)
	out, err := json.Marshal(stripped)
	require.NoError(t, err)
	assert.Equal(t, "<image omitted: 27 bytes>", gjson.GetBytes(out, "output.frames.0.image_url").String())
	assert.Equal(t, "<image omitted: 29 bytes>", gjson.GetBytes(out, "output.frames.1.image_url").String())
	assert.Equal(t, 0.5, gjson.GetBytes(out, "output.frames.1.timestamp_seconds").Float())
	assert.Equal(t, "<audio omitted: 30 bytes>", gjson.GetBytes(out, "output.audio.audio_url").String())
	assert.Equal(t, "call_1", gjson.GetBytes(out, "call_id").String())

	original, err := json.Marshal(msg)
	require.NoError(t, err)
	assert.Equal(t, body, string(original), "the receiver must not be modified")

	var call ResponsesMessage
	require.NoError(t, json.Unmarshal([]byte(`{"type":"video_read_call","call_id":"call_1","video_id":"vid_1"}`), &call))
	_, changed = call.WithoutVideoReadMedia()
	assert.False(t, changed)
}

// videoReadOutputItem returns a client-run video_read_call_output with frames frames of urlBytes
// bytes each, and an audio clip.
func videoReadOutputItem(frames, urlBytes int) string {
	payload := strings.Repeat("A", urlBytes-len("data:image/jpeg;base64,"))
	var b strings.Builder
	b.WriteString(`{"type":"video_read_call_output","call_id":"call_1","execution":"client","status":"completed","output":{"frames":[`)
	for i := 0; i < frames; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"timestamp_seconds":%d.25,"image_url":"data:image/jpeg;base64,%s"}`, i, payload)
	}
	b.WriteString(`],"audio":{"start_seconds":0,"audio_url":"data:audio/wav;base64,UklGRg=="}}}`)
	return b.String()
}

// TestWithoutVideoReadMediaKeepsEveryOtherByte pins that only the media URLs change: every other
// byte of the item, numbers and key order included, is the original's.
func TestWithoutVideoReadMediaKeepsEveryOtherByte(t *testing.T) {
	body := `{"type":"video_read_call_output","call_id":"call_1","output":{"frames":[{"timestamp_seconds":1.50,"image_url":"data:image/jpeg;base64,AAAA"},{"image_url":"","timestamp_seconds":2e0},{"timestamp_seconds":3,"image_url":"data:image/jpeg;base64,BB\"B"}],"audio":{"audio_url":"data:audio/wav;base64,UklGRg==","start_seconds":0}},"status":"completed"}`
	var msg ResponsesMessage
	require.NoError(t, json.Unmarshal([]byte(body), &msg))
	stripped, changed := msg.WithoutVideoReadMedia()
	require.True(t, changed)
	out, err := stripped.MarshalJSON() // json.Marshal would HTML-escape the placeholders' < and >
	require.NoError(t, err)
	want := strings.NewReplacer(
		`"data:image/jpeg;base64,AAAA"`, `"<image omitted: 27 bytes>"`,
		`"data:image/jpeg;base64,BB\"B"`, `"<image omitted: 27 bytes>"`,
		`"data:audio/wav;base64,UklGRg=="`, `"<audio omitted: 30 bytes>"`,
	).Replace(body)
	assert.Equal(t, want, string(out))
}

// TestWithoutVideoReadMediaRedactsRepeatedKeys pins that a repeated key cannot carry a data URL
// into the logged copy: every image_url of every frame, every frames array, audio object and
// output object is redacted, not only the first a lookup returns.
func TestWithoutVideoReadMediaRedactsRepeatedKeys(t *testing.T) {
	body := `{"type":"video_read_call_output","call_id":"call_1","output":{"frames":[{"image_url":"data:image/jpeg;base64,FIRST","image_url":"data:image/jpeg;base64,SECOND"}],"frames":[{"image_url":"data:image/jpeg;base64,THIRD"}],"audio":{"audio_url":"data:audio/wav;base64,AUD1","audio_url":"data:audio/wav;base64,AUD2"},"audio":{"audio_url":"data:audio/wav;base64,AUD3"}},"output":{"frames":[{"image_url":"data:image/jpeg;base64,FOURTH"}]}}`
	var msg ResponsesMessage
	require.NoError(t, json.Unmarshal([]byte(body), &msg))
	stripped, changed := msg.WithoutVideoReadMedia()
	require.True(t, changed)
	out, err := stripped.MarshalJSON()
	require.NoError(t, err)
	for _, leaked := range []string{"FIRST", "SECOND", "THIRD", "FOURTH", "AUD1", "AUD2", "AUD3"} {
		assert.NotContains(t, string(out), leaked, "a repeated key kept its media")
	}
	assert.Equal(t, 4, strings.Count(string(out), "<image omitted:"))
	assert.Equal(t, 3, strings.Count(string(out), "<audio omitted:"))
}

// TestWithoutVideoReadMediaCopiesTheItemOnce pins that redaction builds the stripped item in one
// pass: the bytes it allocates stay a small multiple of the item, however many frames it has, so a
// long video does not cost frames times the item size before the provider call.
func TestWithoutVideoReadMediaCopiesTheItemOnce(t *testing.T) {
	body := videoReadOutputItem(200, 10_000)
	var msg ResponsesMessage
	require.NoError(t, json.Unmarshal([]byte(body), &msg))

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, changed := msg.WithoutVideoReadMedia()
	runtime.ReadMemStats(&after)
	require.True(t, changed)
	allocated := after.TotalAlloc - before.TotalAlloc
	assert.Less(t, allocated, uint64(3*len(body)), "redacting a %d-byte item with 200 frames allocated %d bytes", len(body), allocated)
}

func BenchmarkWithoutVideoReadMedia(b *testing.B) {
	var msg ResponsesMessage
	require.NoError(b, json.Unmarshal([]byte(videoReadOutputItem(100, 10_000)), &msg))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		msg.WithoutVideoReadMedia()
	}
}

func TestDeepCopyResponsesMessageCopiesVideoReference(t *testing.T) {
	original := ResponsesMessage{
		Role: Ptr(ResponsesInputMessageRoleUser),
		Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{
			Type: ResponsesInputMessageContentBlockTypeVideoReference, VideoID: Ptr("vid_1"), Execution: Ptr("client"),
		}}},
	}
	got := DeepCopyResponsesMessage(original).Content.ContentBlocks[0]
	src := original.Content.ContentBlocks[0]
	require.NotNil(t, got.VideoID)
	require.NotNil(t, got.Execution)
	assert.Equal(t, "vid_1", *got.VideoID)
	assert.Equal(t, "client", *got.Execution)
	assert.NotSame(t, src.VideoID, got.VideoID)
	assert.NotSame(t, src.Execution, got.Execution)
}

// TestResponsesPersistentReasoningWireShapes pins reasoning.experimental.persistent through decode
// and encode, the clock tool, and the items a persistent run emits round-tripping byte for byte.
func TestResponsesPersistentReasoningWireShapes(t *testing.T) {
	var params ResponsesParameters
	require.NoError(t, json.Unmarshal([]byte(`{"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"}]}`), &params))
	require.NotNil(t, params.Reasoning)
	require.NotNil(t, params.Reasoning.Experimental)
	require.NotNil(t, params.Reasoning.Experimental.Persistent)
	assert.Equal(t, "24h", *params.Reasoning.Experimental.Persistent.Deadline)
	require.Len(t, params.Tools, 1)
	assert.Equal(t, ResponsesToolTypeClock, params.Tools[0].Type)
	tool, err := json.Marshal(params.Tools[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"clock"}`, string(tool))

	for _, body := range []string{
		`{"type":"reasoning_deadline","id":"rd_1","deadline":"2026-12-16T12:00:00Z","reason":"activated"}`,
		`{"type":"current_time_reminder","id":"ctr_1","current_time":"2026-12-15T13:00:00Z"}`,
		`{"type":"clock_call","id":"cc_1","call_id":"call_9"}`,
		`{"type":"clock_call_output","id":"cco_1","call_id":"call_9","output":"2026-12-15T13:00:01Z"}`,
	} {
		var msg ResponsesMessage
		require.NoError(t, json.Unmarshal([]byte(body), &msg))
		require.True(t, msg.IsVerbatimItem(), body)
		out, err := json.Marshal(msg)
		require.NoError(t, err)
		assert.Equal(t, body, string(out))
	}
}

// WithDefaults shapes Responses for the OpenAI-compatible integration routes (/openai and the
// routes built on it), which do not carry Anthropic's stop_sequence and stop_details. Native
// /v1/responses serializes the response as-is and keeps both.
func TestWithDefaultsOmitsStopSequenceAndStopDetails(t *testing.T) {
	resp := &BifrostResponsesResponse{
		StopReason:   new("stop"),
		StopSequence: new("5"),
		StopDetails:  &ResponsesStopDetails{Type: "refusal", Category: new("cyber"), Explanation: new("declined")},
	}

	native, err := Marshal(resp)
	require.NoError(t, err)
	assert.Equal(t, "5", gjson.GetBytes(native, "stop_sequence").String(), string(native))
	assert.Equal(t, "cyber", gjson.GetBytes(native, "stop_details.category").String(), string(native))

	encoded, err := Marshal(resp.WithDefaults())
	require.NoError(t, err)
	assert.Equal(t, "stop", gjson.GetBytes(encoded, "stop_reason").String(), string(encoded))
	assert.False(t, gjson.GetBytes(encoded, "stop_sequence").Exists(), string(encoded))
	assert.False(t, gjson.GetBytes(encoded, "stop_details").Exists(), string(encoded))

	stream, err := Marshal((&BifrostResponsesStreamResponse{
		Type:     ResponsesStreamResponseTypeCompleted,
		Response: resp,
	}).WithDefaults())
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(stream, "response.stop_sequence").Exists(), string(stream))
	assert.False(t, gjson.GetBytes(stream, "response.stop_details").Exists(), string(stream))
}

// responsesRequestWithBlocks builds a Responses request with one user message holding blocks.
func responsesRequestWithBlocks(blocks ...ResponsesMessageContentBlock) *BifrostResponsesRequest {
	return &BifrostResponsesRequest{Input: []ResponsesMessage{{Role: new(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentBlocks: blocks}}}}
}

func TestResponsesRequestRangeStrings(t *testing.T) {
	req := &BifrostResponsesRequest{
		Input: []ResponsesMessage{
			{ID: new("msg-1"), Role: new(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentStr: new("hello")}},
			{Role: new(ResponsesInputMessageRoleUser), Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
				{Type: ResponsesInputMessageContentBlockTypeText, Text: new("look")},
				{Type: ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &ResponsesInputMessageContentBlockImage{ImageURL: new("gs://b/i.png"), Detail: new("high")}},
				{Type: ResponsesInputMessageContentBlockTypeFile, FileID: new("file-1"), ResponsesInputMessageContentBlockFile: &ResponsesInputMessageContentBlockFile{FileURL: new("s3://b/d.pdf"), Filename: new("d.pdf")}},
				{Type: ResponsesInputMessageContentBlockTypeAudio, Audio: &ResponsesInputMessageContentBlockAudio{Format: "wav", Data: "QUJD"}},
			}}},
			{Role: new(ResponsesInputMessageRoleAssistant), Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
				{Type: ResponsesOutputMessageContentTypeText, Text: new("earlier answer"), ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{}},
				{ResponsesOutputMessageContentRefusal: &ResponsesOutputMessageContentRefusal{Refusal: "no"}},
			}}},
		},
		Params: &ResponsesParameters{Instructions: new("be brief"), User: new("u-1"), Temperature: new(0.5)},
	}
	var got []string
	complete := req.RangeStrings(func(s string) bool { got = append(got, s); return true })
	assert.True(t, complete)
	assert.Equal(t, []string{"be brief", "u-1", "msg-1", "hello", "look", "gs://b/i.png", "file-1", "s3://b/d.pdf", "d.pdf", "QUJD", "earlier answer", "no"}, got)

	stops := 0
	assert.False(t, req.RangeStrings(func(string) bool { stops++; return false }), "an early stop is incomplete")
	assert.Equal(t, 1, stops)

	unread := map[string]*BifrostResponsesRequest{
		"raw body":          {RawRequestBody: []byte(`{}`)},
		"extra params":      {Params: &ResponsesParameters{ExtraParams: map[string]any{"x": 1}}},
		"tools":             {Params: &ResponsesParameters{Tools: []ResponsesTool{{}}}},
		"tool choice":       {Params: &ResponsesParameters{ToolChoice: &ResponsesToolChoice{}}},
		"text format":       {Params: &ResponsesParameters{Text: &ResponsesTextConfig{Format: &ResponsesTextConfigFormat{Type: "json_schema"}}}},
		"metadata":          {Params: &ResponsesParameters{Metadata: &map[string]any{"k": "v"}}},
		"context mgmt":      {Params: &ResponsesParameters{ContextManagement: json.RawMessage(`[]`)}},
		"function call":     {Input: []ResponsesMessage{{Type: new(ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &ResponsesToolMessage{Arguments: new(`{"uri":"gs://b/o"}`)}}}},
		"reasoning item":    {Input: []ResponsesMessage{{ResponsesReasoning: &ResponsesReasoning{}}}},
		"native parts":      {Input: []ResponsesMessage{{ProviderNativeParts: json.RawMessage(`[{}]`)}}},
		"annotated output":  responsesRequestWithBlocks(ResponsesMessageContentBlock{Text: new("a"), ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{Annotations: []ResponsesOutputMessageContentTextAnnotation{{Type: "url_citation"}}}}),
		"encrypted content": responsesRequestWithBlocks(ResponsesMessageContentBlock{EncryptedContent: new("x")}),
		"signature":         responsesRequestWithBlocks(ResponsesMessageContentBlock{Signature: new("x")}),
		"video id":          responsesRequestWithBlocks(ResponsesMessageContentBlock{VideoID: new("v")}),
	}
	for name, r := range unread {
		assert.False(t, r.RangeStrings(func(string) bool { return true }), name)
		assert.True(t, r.MayNameStorageLocation(), name+": a part the reader skips may name a location")
	}
}

func TestResponsesRequestMayNameStorageLocation(t *testing.T) {
	image := func(url string) *BifrostResponsesRequest {
		return responsesRequestWithBlocks(ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &ResponsesInputMessageContentBlockImage{ImageURL: new(url)}})
	}
	assert.False(t, image("https://example.com/i.png").MayNameStorageLocation())
	assert.False(t, image("data:image/png;base64,QUJD").MayNameStorageLocation())
	assert.True(t, image("gs://team/i.png").MayNameStorageLocation())
	assert.True(t, image("S3://team/i.png").MayNameStorageLocation())
	assert.True(t, (&BifrostResponsesRequest{Params: &ResponsesParameters{Instructions: new("read gs://team/notes")}}).MayNameStorageLocation())
	assert.False(t, (&BifrostResponsesRequest{Params: &ResponsesParameters{Instructions: new("be brief")}}).MayNameStorageLocation())
	assert.False(t, (&BifrostResponsesRequest{}).MayNameStorageLocation())
	rawFile := responsesRequestWithBlocks(ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeFile, ResponsesInputMessageContentBlockFile: &ResponsesInputMessageContentBlockFile{FileContent: json.RawMessage(`"plain"`)}})
	assert.True(t, rawFile.MayNameStorageLocation(), "raw file content is not read, so it may name a location")
}

func TestResponsesRequestMayNameStorageLocationDoesNotAllocate(t *testing.T) {
	req := responsesRequestWithBlocks(
		ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeText, Text: new("describe this")},
		ResponsesMessageContentBlock{Type: ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &ResponsesInputMessageContentBlockImage{ImageURL: new("data:image/png;base64," + strings.Repeat("QUJD", 128<<10))}},
	)
	allocs := testing.AllocsPerRun(20, func() {
		if req.MayNameStorageLocation() {
			t.Fatal("an inline image cannot name a location")
		}
	})
	assert.Zero(t, allocs)
}

// TestResponsesRangeStringsClassifiesEveryField fails when a field is added to a type the Responses
// reader walks, so the new field is either read or reported as incomplete before it ships.
func TestResponsesRangeStringsClassifiesEveryField(t *testing.T) {
	classified := map[reflect.Type][]string{
		reflect.TypeOf(BifrostResponsesRequest{}): {"GatewaySafeguardLog", "GatewaySafeguardReview", "Provider", "Model", "Input", "Params", "Fallbacks",
			"RawRequestBody", "NamespaceToolAliases", "PlaintextToolArgs", "CustomToolNames", "anthropicBillingHeader"},
		reflect.TypeOf(ResponsesParameters{}): {"AccessPrograms", "Background", "BackgroundOptions", "Conversation", "Include", "Instructions",
			"MaxOutputTokens", "MaxToolCalls", "Metadata", "ParallelToolCalls", "PreviousResponseID", "PromptCacheKey", "PromptCacheRetention",
			"PromptCacheOptions", "Reasoning", "SafetyIdentifier", "ServiceTier", "StreamOptions", "Store", "Temperature", "Text", "TopLogProbs",
			"TopP", "ToolChoice", "Tools", "Truncation", "User", "IncludeServerSideToolInvocations", "ContextManagement", "ExtraParams"},
		reflect.TypeOf(ResponsesMessage{}): {"ID", "Type", "Status", "Phase", "Role", "Content", "OutputConfig", "Author", "Recipient",
			"ToolSearchOutputTools", "AdditionalTools", "ProviderNativeParts", "ResponsesToolMessage", "CacheControl",
			"ResponsesReasoning", "rawPreserved"},
		reflect.TypeOf(ResponsesMessageContentBlock{}): {"Type", "FileID", "Text", "Signature", "ToolName", "EncryptedContent",
			"ResponsesInputMessageContentBlockImage", "ResponsesInputMessageContentBlockFile", "Audio", "AudioURL", "AudioFormat", "VideoID",
			"Execution", "ResponsesOutputMessageContentText", "ResponsesOutputMessageContentRefusal", "ResponsesOutputMessageContentRenderedContent",
			"ResponsesOutputMessageContentCompaction", "ResponsesOutputMessageContentFallback", "ToolChange", "CacheControl", "Citations",
			"MediaResolution", "VideoMetadata", "PromptCacheBreakpoint", "GuardContent"},
		reflect.TypeOf(ResponsesInputMessageContentBlockImage{}): {"ImageURL", "Detail"},
		reflect.TypeOf(ResponsesInputMessageContentBlockFile{}):  {"FileContent", "FileData", "FileURL", "Filename", "FileType"},
		reflect.TypeOf(ResponsesOutputMessageContentText{}):      {"Annotations", "LogProbs"},
	}
	for rt, names := range classified {
		var fields []string
		for i := range rt.NumField() {
			fields = append(fields, rt.Field(i).Name)
		}
		assert.ElementsMatch(t, names, fields, "%s changed: decide whether BifrostResponsesRequest.RangeStrings reads each new field or reports it as incomplete, then list it here", rt.Name())
	}
}
