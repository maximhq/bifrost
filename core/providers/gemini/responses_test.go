package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/internal/memtest"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// TestStripFunctionResponseMediaRefs_AllocationScaling pins the allocation shape of
// the $ref strip.
//
// The loop deletes one top-level key at a time, and every providerUtils.DeleteJSONField
// reserialises the whole function-response document, so N media refs cost N copies of
// it. Today N is small in practice, which is exactly why this went unnoticed: the
// complexity is wrong but the payloads have been forgiving. A tool returning many
// media parts is all it takes for that to stop being true.
//
// memtest compares allocation growth against input growth, so this fails on the
// complexity class rather than on a byte threshold that would encode this machine.
func TestStripFunctionResponseMediaRefs_AllocationScaling(t *testing.T) {
	memtest.AssertAllocScaling(t, func(refs int) []byte {
		var b bytes.Buffer
		b.WriteString(`{"output":"`)
		b.WriteString(strings.Repeat("o", 200))
		b.WriteString(`"`)
		for i := range refs {
			// Each media ref is a {"$ref": ...} placeholder, which is what the strip
			// targets. The long ref value is what makes the payload grow with N.
			b.WriteString(`,"media_`)
			b.WriteString(strings.Repeat("k", 3))
			b.WriteString(itoa(i))
			b.WriteString(`":{"$ref":"`)
			b.WriteString(strings.Repeat("r", 400))
			b.WriteString(`"}`)
		}
		b.WriteString(`}`)
		return b.Bytes()
	}, func(body []byte) {
		stripFunctionResponseMediaRefs(json.RawMessage(body))
	})
}

// itoa avoids pulling strconv in just for the payload builder above.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// Issue #7601: /v1/responses on gemini/* returned no status, and a turn cut short
// by MAX_TOKENS was indistinguishable from a complete one. OpenAI's Responses
// contract (and the Bedrock fix in #4679) sets status "completed" on a finished
// turn and status "incomplete" + incomplete_details on a truncated one. Error
// finish reasons (SAFETY etc.) keep their existing "failed" status.
var geminiResponsesStatusCases = []struct {
	finishReason   FinishReason
	wantType       schemas.ResponsesStreamResponseType
	wantStatus     string
	wantIncomplete string
}{
	{FinishReasonStop, schemas.ResponsesStreamResponseTypeCompleted, schemas.ResponsesResponseStatusCompleted, ""},
	{FinishReasonMaxTokens, schemas.ResponsesStreamResponseTypeIncomplete, schemas.ResponsesResponseStatusIncomplete, schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
	{FinishReasonLanguage, schemas.ResponsesStreamResponseTypeIncomplete, schemas.ResponsesResponseStatusIncomplete, schemas.ResponsesResponseIncompleteReasonContentFilter},
	{FinishReasonSafety, schemas.ResponsesStreamResponseTypeCompleted, "failed", ""},
	// A finish reason with no Bifrost mapping is not a confirmed clean finish.
	{FinishReason("SOME_FUTURE_FINISH_REASON"), schemas.ResponsesStreamResponseTypeIncomplete, schemas.ResponsesResponseStatusIncomplete, ""},
}

func geminiTruncationFixture(finishReason FinishReason) *GenerateContentResponse {
	return &GenerateContentResponse{
		ResponseID:   "resp-7601",
		ModelVersion: "gemini-3-flash-preview",
		Candidates: []*Candidate{{
			Content:      &Content{Role: "model", Parts: []*Part{{Text: "Rome was"}}},
			FinishReason: finishReason,
		}},
		UsageMetadata: &GenerateContentResponseUsageMetadata{PromptTokenCount: 20, CandidatesTokenCount: 37, TotalTokenCount: 57},
	}
}

func assertGeminiResponsesStatus(t *testing.T, gotStatus *string, gotDetails *schemas.ResponsesResponseIncompleteDetails, wantStatus, wantIncomplete string) {
	t.Helper()
	if gotStatus == nil || *gotStatus != wantStatus {
		t.Errorf("status = %v, want %q", gotStatus, wantStatus)
	}
	if wantIncomplete == "" {
		if gotDetails != nil {
			t.Errorf("incomplete_details = %+v, want nil", gotDetails)
		}
		return
	}
	if gotDetails == nil || gotDetails.Reason != wantIncomplete {
		t.Errorf("incomplete_details = %+v, want reason %q", gotDetails, wantIncomplete)
	}
}

func TestGeminiResponsesStatusFromFinishReason(t *testing.T) {
	for _, tc := range geminiResponsesStatusCases {
		t.Run(string(tc.finishReason), func(t *testing.T) {
			resp := geminiTruncationFixture(tc.finishReason).ToResponsesBifrostResponsesResponse()
			assertGeminiResponsesStatus(t, resp.Status, resp.IncompleteDetails, tc.wantStatus, tc.wantIncomplete)
		})
	}
}

func TestGeminiResponsesStreamTerminalFromFinishReason(t *testing.T) {
	for _, tc := range geminiResponsesStatusCases {
		t.Run(string(tc.finishReason), func(t *testing.T) {
			state := &GeminiResponsesStreamState{}
			state.flush()
			events, bErr := geminiTruncationFixture(tc.finishReason).ToBifrostResponsesStream(0, state)
			if bErr != nil {
				t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
			}
			if len(events) == 0 {
				t.Fatal("stream produced no events")
			}
			terminal := events[len(events)-1]
			if terminal.Type != tc.wantType {
				t.Errorf("terminal event type = %q, want %q", terminal.Type, tc.wantType)
			}
			if terminal.Response == nil {
				t.Fatal("terminal event carries no response")
			}
			assertGeminiResponsesStatus(t, terminal.Response.Status, terminal.Response.IncompleteDetails, tc.wantStatus, tc.wantIncomplete)
		})
	}
}

// Gemini has no tool-call finish reason, so a turn that ends on a function call reports
// STOP. The Responses conversion must report tool_calls for it, as the chat conversion
// does, or the /anthropic route answers stop_reason end_turn after a tool_use block.
// toolSearchName makes the stream treat the call as the caller's client tool_search.
var geminiToolTurnStopReasonCases = []struct {
	name           string
	part           *Part
	finishReason   FinishReason
	toolSearchName string
	want           string
}{
	{"function call on STOP", &Part{FunctionCall: &FunctionCall{Name: "get_weather", Args: json.RawMessage(`{"city":"Paris"}`)}}, FinishReasonStop, "", "tool_calls"},
	{"client tool_search on STOP", &Part{FunctionCall: &FunctionCall{Name: "tool_search", Args: json.RawMessage(`{"query":"weather"}`)}}, FinishReasonStop, "tool_search", "tool_calls"},
	{"text on STOP", &Part{Text: "Rome was"}, FinishReasonStop, "", "stop"},
	{"function call cut off by MAX_TOKENS", &Part{FunctionCall: &FunctionCall{Name: "get_weather", Args: json.RawMessage(`{"city":"Paris"}`)}}, FinishReasonMaxTokens, "", "length"},
}

func geminiToolTurnFixture(part *Part, finishReason FinishReason) *GenerateContentResponse {
	resp := geminiTruncationFixture(finishReason)
	resp.Candidates[0].Content.Parts = []*Part{part}
	return resp
}

func TestGeminiResponsesToolTurnStopReason(t *testing.T) {
	for _, tc := range geminiToolTurnStopReasonCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := geminiToolTurnFixture(tc.part, tc.finishReason).ToResponsesBifrostResponsesResponse()
			require.NotNil(t, resp.StopReason)
			assert.Equal(t, tc.want, *resp.StopReason)
		})
	}
}

func TestGeminiResponsesStreamToolTurnStopReason(t *testing.T) {
	for _, tc := range geminiToolTurnStopReasonCases {
		t.Run(tc.name, func(t *testing.T) {
			state := &GeminiResponsesStreamState{}
			state.flush()
			state.ClientToolSearchName = tc.toolSearchName
			events, bErr := geminiToolTurnFixture(tc.part, tc.finishReason).ToBifrostResponsesStream(0, state)
			require.Nil(t, bErr)
			require.NotEmpty(t, events)
			terminal := events[len(events)-1]
			require.NotNil(t, terminal.Response)
			require.NotNil(t, terminal.Response.StopReason)
			assert.Equal(t, tc.want, *terminal.Response.StopReason)
		})
	}
}

// TestGeminiResponsesStreamMalformedCallStopReason pins that a streamed call Gemini abandons
// with MALFORMED_FUNCTION_CALL keeps stop_reason stop: only a clean STOP is a tool turn, so
// /anthropic does not answer tool_use for a call with cut-off arguments.
func TestGeminiResponsesStreamMalformedCallStopReason(t *testing.T) {
	chunks := []string{
		`{"modelVersion":"gemini-3.7-flash","candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","id":"c1","willContinue":true,"partialArgs":[{"jsonPath":"$.city","stringValue":"Par","willContinue":true}]}}]}}]}`,
		`{"modelVersion":"gemini-3.7-flash","candidates":[{"index":0,"finishReason":"MALFORMED_FUNCTION_CALL","content":{"role":"model","parts":[]}}]}`,
	}
	state := &GeminiResponsesStreamState{}
	state.flush()
	var events []*schemas.BifrostResponsesStreamResponse
	for _, c := range chunks {
		var chunk GenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(c), &chunk))
		out, bErr := chunk.ToBifrostResponsesStream(len(events), state)
		require.Nil(t, bErr)
		events = append(events, out...)
	}
	require.NotEmpty(t, events)
	terminal := events[len(events)-1].Response
	require.NotNil(t, terminal)
	require.NotNil(t, terminal.StopReason)
	assert.Equal(t, "stop", *terminal.StopReason)
	require.NotNil(t, terminal.Status)
	assert.Equal(t, "failed", *terminal.Status)
	require.Len(t, terminal.Output, 1)
	require.NotNil(t, terminal.Output[0].Status)
	assert.Equal(t, "incomplete", *terminal.Output[0].Status)
}

// nilPartBeforeTextFixture is a STOP turn whose candidate parts open with a nil
// entry (a JSON null decodes to a nil *Part) followed by valid text.
func nilPartBeforeTextFixture() *GenerateContentResponse {
	resp := geminiTruncationFixture(FinishReasonStop)
	resp.Candidates[0].Content.Parts = []*Part{nil, {Text: "Rome was"}}
	return resp
}

// TestGeminiResponsesNilPartBeforeText pins that the unary Responses converter skips a
// nil candidate part and still emits the valid text after it.
func TestGeminiResponsesNilPartBeforeText(t *testing.T) {
	var resp *schemas.BifrostResponsesResponse
	require.NotPanics(t, func() { resp = nilPartBeforeTextFixture().ToResponsesBifrostResponsesResponse() })
	require.NotNil(t, resp)
	var texts []string
	for _, item := range resp.Output {
		if item.Content == nil {
			continue
		}
		for _, block := range item.Content.ContentBlocks {
			if block.Text != nil {
				texts = append(texts, *block.Text)
			}
		}
	}
	assert.Equal(t, []string{"Rome was"}, texts, "text after the nil part must survive")
	assertGeminiResponsesStatus(t, resp.Status, resp.IncompleteDetails, "completed", "")
}

// TestGeminiResponsesStreamNilPartBeforeTextCompletes pins that the Responses stream
// converter skips a nil candidate part, streams the valid text after it, and still
// reaches response.completed.
func TestGeminiResponsesStreamNilPartBeforeTextCompletes(t *testing.T) {
	state := &GeminiResponsesStreamState{}
	state.flush()
	var events []*schemas.BifrostResponsesStreamResponse
	var bErr *schemas.BifrostError
	require.NotPanics(t, func() { events, bErr = nilPartBeforeTextFixture().ToBifrostResponsesStream(0, state) })
	require.Nil(t, bErr)
	require.NotEmpty(t, events)
	var deltas string
	for _, ev := range events {
		if ev.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta && ev.Delta != nil {
			deltas += *ev.Delta
		}
	}
	assert.Equal(t, "Rome was", deltas, "text after the nil part must be streamed")
	assert.Equal(t, schemas.ResponsesStreamResponseTypeCompleted, events[len(events)-1].Type, "stream must reach its terminal event")
}

// Issue #7601: response.incomplete is a terminal event. The GenAI stream egress handled
// only response.completed, so a truncated turn lost its final chunk (finishReason and
// usage). A provider that reports truncation only via incomplete_details must still
// surface MAX_TOKENS rather than STOP.
func TestToGeminiResponsesStreamResponse_IncompleteCarriesFinishReason(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response *schemas.BifrostResponsesResponse
		want     FinishReason
	}{
		{"stop reason length", &schemas.BifrostResponsesResponse{StopReason: schemas.Ptr("length")}, FinishReasonMaxTokens},
		{"incomplete_details only", &schemas.BifrostResponsesResponse{
			IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
		}, FinishReasonMaxTokens},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.response.Usage = &schemas.ResponsesResponseUsage{InputTokens: 20, OutputTokens: 16, TotalTokens: 36}
			out := ToGeminiResponsesStreamResponse(&schemas.BifrostResponsesStreamResponse{
				Type:     schemas.ResponsesStreamResponseTypeIncomplete,
				Response: tc.response,
			}, NewBifrostToGeminiStreamState())
			if out == nil || len(out.Candidates) == 0 {
				t.Fatalf("response.incomplete produced no GenAI chunk: %+v", out)
			}
			if got := out.Candidates[0].FinishReason; got != tc.want {
				t.Errorf("finishReason = %q, want %q", got, tc.want)
			}
			if out.UsageMetadata == nil || out.UsageMetadata.CandidatesTokenCount != 16 {
				t.Errorf("final chunk must carry usage, got %+v", out.UsageMetadata)
			}
		})
	}
}

// Follow-up to #7601: when thinking consumes the whole output budget, Gemini's
// streaming endpoint answers 200 with an empty SSE body -- no chunk, no finishReason.
// The finalize path then synthesized a bare response.completed with no status, no
// model and no created/in_progress, so the turn looked complete. A stream that ends
// without any finishReason never reached a clean finish: it must end incomplete,
// with incomplete_details left null because the upstream gave no reason.
func TestGeminiResponsesStreamWithoutFinishReasonEndsIncomplete(t *testing.T) {
	noopPostHook := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}
	for _, tc := range []struct {
		name      string
		body      string
		wantTypes []schemas.ResponsesStreamResponseType
	}{
		{"empty body", "", []schemas.ResponsesStreamResponseType{
			schemas.ResponsesStreamResponseTypeCreated,
			schemas.ResponsesStreamResponseTypeInProgress,
			schemas.ResponsesStreamResponseTypeIncomplete,
		}},
		{"content then EOF", `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Rome was"}]}}],"modelVersion":"gemini-2.5-flash"}` + "\n\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()

			stream, bErr := HandleGeminiResponsesStream(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
				&fasthttp.Client{}, ts.URL+"/models/gemini-2.5-flash:streamGenerateContent?alt=sse", []byte(`{}`),
				map[string]string{"Accept": "text/event-stream"}, nil, 30, false, false, schemas.Gemini, "gemini-2.5-flash",
				noopPostHook, nil, testNoopLogger{}, func(context.Context) {})
			if bErr != nil {
				t.Fatalf("stream setup failed: %v", bErr)
			}
			var events []*schemas.BifrostResponsesStreamResponse
			for chunk := range stream {
				if chunk.BifrostError != nil {
					t.Fatalf("unexpected stream error: %+v", chunk.BifrostError.Error)
				}
				if chunk.BifrostResponsesStreamResponse != nil {
					events = append(events, chunk.BifrostResponsesStreamResponse)
				}
			}
			if len(events) == 0 {
				t.Fatal("stream produced no events")
			}
			if tc.wantTypes != nil {
				var got []schemas.ResponsesStreamResponseType
				for _, e := range events {
					got = append(got, e.Type)
				}
				if len(got) != len(tc.wantTypes) {
					t.Fatalf("event types = %v, want %v", got, tc.wantTypes)
				}
				for i := range got {
					if got[i] != tc.wantTypes[i] {
						t.Fatalf("event types = %v, want %v", got, tc.wantTypes)
					}
				}
			}
			terminal := events[len(events)-1]
			if terminal.Type != schemas.ResponsesStreamResponseTypeIncomplete {
				t.Errorf("terminal event type = %q, want %q", terminal.Type, schemas.ResponsesStreamResponseTypeIncomplete)
			}
			if terminal.Response == nil {
				t.Fatal("terminal event carries no response")
			}
			if terminal.Response.Status == nil || *terminal.Response.Status != schemas.ResponsesResponseStatusIncomplete {
				t.Errorf("status = %v, want %q", terminal.Response.Status, schemas.ResponsesResponseStatusIncomplete)
			}
			if terminal.Response.IncompleteDetails != nil {
				t.Errorf("incomplete_details = %+v, want nil (upstream gave no reason)", terminal.Response.IncompleteDetails)
			}
			if terminal.Response.Model != "gemini-2.5-flash" {
				t.Errorf("model = %q, want %q", terminal.Response.Model, "gemini-2.5-flash")
			}
		})
	}
}

// The stream loop must treat a refused prompt's response.failed as the final chunk: sent with
// the stream-end indicator (post-hooks finalize logging and the trace span on it) and followed
// by nothing, since the finalizer has no terminal left to emit.
func TestGeminiResponsesStreamPromptBlockedEndsOnFailed(t *testing.T) {
	var finalTypes []schemas.ResponsesStreamResponseType
	postHook := func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if final, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool); final && result != nil && result.ResponsesStreamResponse != nil {
			finalTypes = append(finalTypes, result.ResponsesStreamResponse.Type)
		}
		return result, err
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: " + geminiPromptBlockedBody + "\n\n"))
	}))
	defer ts.Close()

	stream, bErr := HandleGeminiResponsesStream(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		&fasthttp.Client{}, ts.URL+"/models/gemini-4-argon:streamGenerateContent?alt=sse", []byte(`{}`),
		map[string]string{"Accept": "text/event-stream"}, nil, 30, false, false, schemas.Vertex, "gemini-4-argon",
		postHook, nil, testNoopLogger{}, func(context.Context) {})
	if bErr != nil {
		t.Fatalf("stream setup failed: %v", bErr)
	}
	var got []schemas.ResponsesStreamResponseType
	for chunk := range stream {
		if chunk.BifrostError != nil {
			t.Fatalf("unexpected stream error: %+v", chunk.BifrostError.Error)
		}
		if chunk.BifrostResponsesStreamResponse != nil {
			got = append(got, chunk.BifrostResponsesStreamResponse.Type)
		}
	}
	want := []schemas.ResponsesStreamResponseType{
		schemas.ResponsesStreamResponseTypeCreated,
		schemas.ResponsesStreamResponseTypeInProgress,
		schemas.ResponsesStreamResponseTypeFailed,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(finalTypes, []schemas.ResponsesStreamResponseType{schemas.ResponsesStreamResponseTypeFailed}) {
		t.Fatalf("chunks sent with the stream-end indicator = %v, want only response.failed", finalTypes)
	}
}

// Follow-up to #7601: OpenAI marks the output item that was being written when the
// cap hit as status "incomplete". The response-level status was fixed, but the
// truncated message item still reported "completed".
func TestGeminiResponsesTruncatedOutputItemIncomplete(t *testing.T) {
	resp := geminiTruncationFixture(FinishReasonMaxTokens).ToResponsesBifrostResponsesResponse()
	assertLastOutputItemStatus(t, "non-stream", resp.Output, schemas.ResponsesResponseStatusIncomplete)

	state := &GeminiResponsesStreamState{}
	state.flush()
	events, bErr := geminiTruncationFixture(FinishReasonMaxTokens).ToBifrostResponsesStream(0, state)
	if bErr != nil {
		t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
	}
	assertLastOutputItemStatus(t, "stream terminal", events[len(events)-1].Response.Output, schemas.ResponsesResponseStatusIncomplete)

	// A complete turn keeps its item completed.
	done := geminiTruncationFixture(FinishReasonStop).ToResponsesBifrostResponsesResponse()
	assertLastOutputItemStatus(t, "complete turn", done.Output, "completed")
}

func assertLastOutputItemStatus(t *testing.T, label string, output []schemas.ResponsesMessage, want string) {
	t.Helper()
	if len(output) == 0 {
		t.Fatalf("%s: no output items", label)
	}
	last := output[len(output)-1]
	if last.Status == nil || *last.Status != want {
		t.Errorf("%s: last output item status = %v, want %q", label, derefStatus(last.Status), want)
	}
}

func derefStatus(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// A terminal chunk that carries finishReason but no content (thinking used the whole
// budget) opens no item, so it cannot close the stream itself. Its finishReason must
// still reach the terminal event rather than being reported as an unknown finish.
func TestGeminiResponsesStreamContentlessFinishReasonReachesTerminal(t *testing.T) {
	state := &GeminiResponsesStreamState{}
	state.flush()
	chunk := &GenerateContentResponse{
		ModelVersion:  "gemini-2.5-flash",
		Candidates:    []*Candidate{{Content: &Content{Role: "model"}, FinishReason: FinishReasonMaxTokens}},
		UsageMetadata: &GenerateContentResponseUsageMetadata{PromptTokenCount: 23, ThoughtsTokenCount: 12, TotalTokenCount: 35},
	}
	events, bErr := chunk.ToBifrostResponsesStream(0, state)
	if bErr != nil {
		t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
	}
	events = append(events, FinalizeGeminiResponsesStream(state, chunk.UsageMetadata, len(events))...)
	terminal := events[len(events)-1]
	if terminal.Type != schemas.ResponsesStreamResponseTypeIncomplete {
		t.Fatalf("terminal event type = %q, want %q", terminal.Type, schemas.ResponsesStreamResponseTypeIncomplete)
	}
	assertGeminiResponsesStatus(t, terminal.Response.Status, terminal.Response.IncompleteDetails,
		schemas.ResponsesResponseStatusIncomplete, schemas.ResponsesResponseIncompleteReasonMaxOutputTokens)
}

// geminiPromptBlockedBody is the raw Vertex body for a prompt refused before generation:
// no candidates, the reason carried only by promptFeedback.
const geminiPromptBlockedBody = `{"promptFeedback":{"blockReason":"SAFETY","blockReasonMessage":"The prompt is blocked due to safety"},"usageMetadata":{"trafficType":"ON_DEMAND"},"modelVersion":"gemini-4-argon"}`

// A blocked prompt used to normalize to status "completed" with empty output and no error,
// indistinguishable from an empty answer. It reports failed with OpenAI's invalid_prompt code
// (content_filter is not a valid ResponseError code) and keeps stop_reason content_filter.
func TestGeminiResponsesPromptBlockedReportsFailed(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantStatus  string
		wantMessage string
	}{
		{name: "message", body: geminiPromptBlockedBody, wantStatus: schemas.ResponsesResponseStatusFailed, wantMessage: "The prompt is blocked due to safety"},
		{name: "reason only", body: `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"modelVersion":"gemini-4-argon"}`, wantStatus: schemas.ResponsesResponseStatusFailed, wantMessage: "PROHIBITED_CONTENT"},
		{name: "unspecified reason is not a block", body: `{"promptFeedback":{"blockReason":"BLOCK_REASON_UNSPECIFIED"},"modelVersion":"gemini-4-argon"}`, wantStatus: schemas.ResponsesResponseStatusCompleted},
		{name: "feedback beside a candidate is not a block", body: `{"promptFeedback":{"safetyRatings":[{"category":"HARM_CATEGORY_HARASSMENT","probability":"NEGLIGIBLE"}]},"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"modelVersion":"gemini-4-argon"}`, wantStatus: schemas.ResponsesResponseStatusCompleted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var geminiResp GenerateContentResponse
			if err := sonic.Unmarshal([]byte(tt.body), &geminiResp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			resp := geminiResp.ToResponsesBifrostResponsesResponse().WithDefaults()
			if resp.Status == nil || *resp.Status != tt.wantStatus {
				t.Fatalf("status = %s, want %q", derefStatus(resp.Status), tt.wantStatus)
			}
			if tt.wantMessage == "" {
				if resp.Error != nil {
					t.Fatalf("error = %+v, want nil", resp.Error)
				}
				return
			}
			if resp.Error == nil || resp.Error.Code != "invalid_prompt" || resp.Error.Message != tt.wantMessage {
				t.Fatalf("error = %+v, want code invalid_prompt message %q", resp.Error, tt.wantMessage)
			}
			if resp.StopReason == nil || *resp.StopReason != "content_filter" {
				t.Fatalf("stop_reason = %s, want content_filter", derefStatus(resp.StopReason))
			}
			if len(resp.Output) != 0 {
				t.Fatalf("output = %d items, want none", len(resp.Output))
			}
		})
	}
}

// The streamed block chunk must close the stream itself with a response.failed terminal
// carrying the reason, rather than leaving the finalizer to report an unexplained incomplete.
func TestGeminiResponsesStreamPromptBlockedReportsFailed(t *testing.T) {
	state := acquireGeminiResponsesStreamState()
	defer releaseGeminiResponsesStreamState(state)
	var chunk GenerateContentResponse
	if err := sonic.Unmarshal([]byte(geminiPromptBlockedBody), &chunk); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	events, bErr := chunk.ToBifrostResponsesStream(0, state)
	if bErr != nil {
		t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
	}
	if len(events) == 0 {
		t.Fatal("no events emitted for the blocked chunk")
	}
	terminal := events[len(events)-1]
	if terminal.Type != schemas.ResponsesStreamResponseTypeFailed {
		t.Fatalf("terminal event type = %q, want %q", terminal.Type, schemas.ResponsesStreamResponseTypeFailed)
	}
	if terminal.Response == nil || terminal.Response.Status == nil || *terminal.Response.Status != schemas.ResponsesResponseStatusFailed {
		t.Fatalf("terminal status = %+v, want failed", terminal.Response)
	}
	if terminal.Response.Error == nil || terminal.Response.Error.Code != "invalid_prompt" || terminal.Response.Error.Message != "The prompt is blocked due to safety" {
		t.Fatalf("terminal error = %+v, want invalid_prompt with the block message", terminal.Response.Error)
	}
	if terminal.Response.StopReason == nil || *terminal.Response.StopReason != "content_filter" {
		t.Fatalf("terminal stop_reason = %s, want content_filter", derefStatus(terminal.Response.StopReason))
	}
	if extra := FinalizeGeminiResponsesStream(state, chunk.UsageMetadata, len(events)); len(extra) != 0 {
		t.Fatalf("finalize emitted %d events after the terminal, want none", len(extra))
	}
}

// responsesToolOutputHasRefKey reports whether any object at any depth of raw has a "$ref"
// key. Gemini reads {"$ref": "<displayName>"} inside function_response.response as a pointer
// to a multimodal part (#7694).
func responsesToolOutputHasRefKey(raw []byte) bool {
	var found bool
	var walk func(v gjson.Result)
	walk = func(v gjson.Result) {
		v.ForEach(func(key, value gjson.Result) bool {
			if v.IsObject() && key.String() == "$ref" {
				found = true
				return false
			}
			if value.IsObject() || value.IsArray() {
				walk(value)
			}
			return !found
		})
	}
	walk(gjson.ParseBytes(raw))
	return found
}

// TestConvertResponsesMessagesToGeminiContents_FunctionOutputRefKeyStaysOpaque pins the
// Responses API twin of #7694: a function_call_output whose text is a JSON object holding a
// "$ref" key anywhere must reach Gemini as an opaque string under "output", not embedded as
// raw JSON, for both the string form and the content-block form of the output. Output without
// "$ref" keeps the structured embedding.
func TestConvertResponsesMessagesToGeminiContents_FunctionOutputRefKeyStaysOpaque(t *testing.T) {
	const refOutput = `{"schema":{"$ref":"#/components/schemas/SOM_computer_post_response"}}`
	const plainOutput = `{"temperature":22,"condition":"sunny"}`

	build := func(output *schemas.ResponsesToolMessageOutputStruct) []schemas.ResponsesMessage {
		return []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Fetch the spec, then reply ok.")},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr("c1"),
					Name:      schemas.Ptr("bash"),
					Arguments: schemas.Ptr(`{"command":"cat spec.json"}`),
				},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("c1"),
					Name:   schemas.Ptr("bash"),
					Output: output,
				},
			},
		}
	}

	functionResponse := func(t *testing.T, msgs []schemas.ResponsesMessage) []byte {
		t.Helper()
		contents, _, err := convertResponsesMessagesToGeminiContents(msgs, "gemini-flash-latest", schemas.Gemini)
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		for _, c := range contents {
			for _, p := range c.Parts {
				if p.FunctionResponse != nil {
					return p.FunctionResponse.Response
				}
			}
		}
		t.Fatal("no functionResponse part produced")
		return nil
	}

	t.Run("string output with nested $ref is wrapped as opaque text", func(t *testing.T) {
		resp := functionResponse(t, build(&schemas.ResponsesToolMessageOutputStruct{
			ResponsesToolCallOutputStr: schemas.Ptr(refOutput),
		}))
		if responsesToolOutputHasRefKey(resp) {
			t.Errorf("function_response.response must not carry a $ref key: %s", resp)
		}
		if got := gjson.GetBytes(resp, "output"); got.Type != gjson.String || got.String() != refOutput {
			t.Errorf("tool text must survive verbatim as a string under \"output\", got %s", resp)
		}
	})

	t.Run("text block output with nested $ref is wrapped as opaque text", func(t *testing.T) {
		resp := functionResponse(t, build(&schemas.ResponsesToolMessageOutputStruct{
			ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{{
				Type: schemas.ResponsesInputMessageContentBlockTypeText,
				Text: schemas.Ptr(refOutput),
			}},
		}))
		if responsesToolOutputHasRefKey(resp) {
			t.Errorf("function_response.response must not carry a $ref key: %s", resp)
		}
		if got := gjson.GetBytes(resp, "output"); got.Type != gjson.String || got.String() != refOutput {
			t.Errorf("tool text must survive verbatim as a string under \"output\", got %s", resp)
		}
	})

	t.Run("unicode-escaped $ref key is wrapped as opaque text", func(t *testing.T) {
		// JSON allows any character of a key to be escaped; "$r\u0065f" decodes to "$ref".
		escaped := `{"schema":{"$r\u0065f":"#/x"}}`
		resp := functionResponse(t, build(&schemas.ResponsesToolMessageOutputStruct{
			ResponsesToolCallOutputStr: schemas.Ptr(escaped),
		}))
		if responsesToolOutputHasRefKey(resp) {
			t.Errorf("function_response.response must not carry a $ref key: %s", resp)
		}
		if got := gjson.GetBytes(resp, "output"); got.Type != gjson.String || got.String() != escaped {
			t.Errorf("tool text must survive verbatim as a string under \"output\", got %s", resp)
		}
	})

	t.Run("JSON output without $ref keeps the structured embedding", func(t *testing.T) {
		resp := functionResponse(t, build(&schemas.ResponsesToolMessageOutputStruct{
			ResponsesToolCallOutputStr: schemas.Ptr(plainOutput),
		}))
		if got := gjson.GetBytes(resp, "output"); !got.IsObject() || got.Get("temperature").Int() != 22 {
			t.Errorf("plain JSON output must still be embedded as a structured object, got %s", resp)
		}
	})
}

// TestConvertResponsesToolsToGemini_FunctionWithoutSchema verifies that a function tool
// declared without a schema (an Anthropic tool with no input_schema converts
// to a ResponsesTool whose ResponsesToolFunction is nil) still reaches Gemini as a
// FunctionDeclaration; dropping it tells the model it has no tools.
func TestConvertResponsesToolsToGemini_FunctionWithoutSchema(t *testing.T) {
	tests := []struct {
		name           string
		tool           schemas.ResponsesTool
		wantName       string
		wantDesc       string
		wantParameters string
	}{
		{
			name: "nil function struct",
			tool: schemas.ResponsesTool{
				Type:        schemas.ResponsesToolTypeFunction,
				Name:        schemas.Ptr("get_time"),
				Description: schemas.Ptr("Returns the current time"),
			},
			wantName: "get_time",
			wantDesc: "Returns the current time",
		},
		{
			name: "nil function struct and no description",
			tool: schemas.ResponsesTool{
				Type: schemas.ResponsesToolTypeFunction,
				Name: schemas.Ptr("ping"),
			},
			wantName: "ping",
		},
		{
			name: "function struct with parameters",
			tool: schemas.ResponsesTool{
				Type: schemas.ResponsesToolTypeFunction,
				Name: schemas.Ptr("lookup"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{
					Parameters: &schemas.ToolFunctionParameters{Type: "object"},
				},
			},
			wantName:       "lookup",
			wantParameters: `{"type":"object","properties":{}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools, err := convertResponsesToolsToGemini([]schemas.ResponsesTool{tt.tool}, false, schemas.Gemini, "gemini-2.5-pro", false)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(tools) != 1 || len(tools[0].FunctionDeclarations) != 1 {
				t.Fatalf("expected exactly one function declaration, got %+v", tools)
			}
			decl := tools[0].FunctionDeclarations[0]
			if decl.Name != tt.wantName {
				t.Errorf("name = %q, want %q", decl.Name, tt.wantName)
			}
			if decl.Description != tt.wantDesc {
				t.Errorf("description = %q, want %q", decl.Description, tt.wantDesc)
			}
			got := ""
			if raw, ok := decl.ParametersJSONSchema.(json.RawMessage); ok {
				got = string(raw)
			} else if decl.ParametersJSONSchema != nil {
				t.Fatalf("unexpected parametersJsonSchema type %T", decl.ParametersJSONSchema)
			}
			if got != tt.wantParameters {
				t.Errorf("parametersJsonSchema = %q, want %q", got, tt.wantParameters)
			}
		})
	}
}

// TestConvertResponsesMessagesToGeminiContents_FunctionResponsesFollowCallOrder verifies that
// function responses follow the order of the preceding function calls. Vertex strips the
// call/response ids and pairs them by position, so results returned in a different order than
// the calls would otherwise be attached to the wrong call.
func TestConvertResponsesMessagesToGeminiContents_FunctionResponsesFollowCallOrder(t *testing.T) {
	call := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr(id),
				Name:      schemas.Ptr("read_file"),
				Arguments: schemas.Ptr(`{}`),
			},
		}
	}
	output := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr(id),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("result " + id)},
			},
		}
	}
	user := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("continue")},
	}

	tests := []struct {
		name     string
		messages []schemas.ResponsesMessage
		wantIDs  []string
	}{
		{
			name:     "out of order results are reordered (last message)",
			messages: []schemas.ResponsesMessage{call("a"), call("b"), call("c"), output("c"), output("a"), output("b")},
			wantIDs:  []string{"a", "b", "c"},
		},
		{
			name:     "out of order results are reordered (flushed by next message)",
			messages: []schemas.ResponsesMessage{call("a"), call("b"), output("b"), output("a"), user},
			wantIDs:  []string{"a", "b"},
		},
		{
			name:     "unmatched results keep relative order at the end",
			messages: []schemas.ResponsesMessage{call("a"), call("b"), output("x"), output("b"), output("y"), output("a")},
			wantIDs:  []string{"a", "b", "x", "y"},
		},
		{
			name:     "in order results are unchanged",
			messages: []schemas.ResponsesMessage{call("a"), call("b"), output("a"), output("b")},
			wantIDs:  []string{"a", "b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			contents, _, err := convertResponsesMessagesToGeminiContents(tt.messages, "gemini-2.5-pro", schemas.Vertex)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var gotIDs []string
			for _, c := range contents {
				for _, p := range c.Parts {
					if p.FunctionResponse != nil {
						gotIDs = append(gotIDs, p.FunctionResponse.ID)
					}
				}
			}
			if len(gotIDs) != len(tt.wantIDs) {
				t.Fatalf("function response ids = %v, want %v", gotIDs, tt.wantIDs)
			}
			for i := range gotIDs {
				if gotIDs[i] != tt.wantIDs[i] {
					t.Fatalf("function response ids = %v, want %v", gotIDs, tt.wantIDs)
				}
			}
		})
	}
}

// The code_interpreter tool has to reach Gemini as its codeExecution tool, or the model
// never runs code at all and the response-side conversion has nothing to convert.
func TestConvertResponsesToolsToGeminiCodeExecution(t *testing.T) {
	t.Run("code_interpreter becomes codeExecution", func(t *testing.T) {
		tools, err := convertResponsesToolsToGemini([]schemas.ResponsesTool{
			{
				Type:                         schemas.ResponsesToolTypeCodeInterpreter,
				ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{},
			},
		}, false, schemas.Gemini, "gemini-2.5-flash", false)
		if err != nil {
			t.Fatalf("convertResponsesToolsToGemini error: %v", err)
		}
		if len(tools) != 1 || tools[0].CodeExecution == nil {
			t.Fatalf("tools = %+v, want one entry carrying CodeExecution", tools)
		}
	})

	// Same mixed-tool restriction as Google Search: a function tool the model cannot
	// otherwise invoke wins over the server-side tool.
	t.Run("dropped alongside a function tool", func(t *testing.T) {
		tools, err := convertResponsesToolsToGemini([]schemas.ResponsesTool{
			{
				Type:                         schemas.ResponsesToolTypeCodeInterpreter,
				ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{},
			},
			{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("get_weather"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{},
			},
		}, false, schemas.Gemini, "gemini-2.5-flash", false)
		if err != nil {
			t.Fatalf("convertResponsesToolsToGemini error: %v", err)
		}
		for _, tool := range tools {
			if tool.CodeExecution != nil {
				t.Fatalf("CodeExecution survived alongside a function tool: %+v", tools)
			}
		}
		if len(tools) != 1 || len(tools[0].FunctionDeclarations) != 1 {
			t.Fatalf("tools = %+v, want the function declaration to survive", tools)
		}
	})

	t.Run("round-trips back to code_interpreter", func(t *testing.T) {
		got := convertGeminiToolsToResponsesTools([]Tool{{CodeExecution: &ToolCodeExecution{}}})
		if len(got) != 1 || got[0].Type != schemas.ResponsesToolTypeCodeInterpreter {
			t.Fatalf("tools = %+v, want one code_interpreter tool", got)
		}
	})
}

// Gemini-native retrieval tools (retrieval.vertexAiSearch, retrieval.vertexRagStore,
// googleSearchRetrieval, ...) have no neutral Responses tool. A /genai request routed
// to Vertex (or a bare model) goes through ToBifrostResponsesRequest and back out
// through ToGeminiResponsesRequest, and these tools used to vanish on the way, so the
// model answered ungrounded with a 200. They must reach the outbound request intact,
// alongside the neutral tools, on every retry attempt.
func TestGenAINativeRetrievalToolsSurviveNeutralRoundTrip(t *testing.T) {
	threshold := float32(0.3)
	in := &GeminiGenerationRequest{
		Model:    "vertex/gemini-2.5-flash",
		Contents: []Content{{Role: "user", Parts: []*Part{{Text: "What does the index say?"}}}},
		Tools: []Tool{
			{Retrieval: &Retrieval{VertexAISearch: &VertexAISearch{Datastore: "projects/p/locations/global/collections/default_collection/dataStores/ds"}}},
			{Retrieval: &Retrieval{VertexRAGStore: &VertexRAGStore{RAGResources: []*VertexRAGStoreRAGResource{{RAGCorpus: "projects/p/locations/us-central1/ragCorpora/c"}}}}},
			{GoogleSearchRetrieval: &GoogleSearchRetrieval{DynamicRetrievalConfig: &DynamicRetrievalConfig{Mode: "MODE_DYNAMIC", DynamicThreshold: &threshold}}},
			{Retrieval: &Retrieval{}},
			{CodeExecution: &ToolCodeExecution{}},
		},
	}
	bifrostReq := in.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	if bifrostReq == nil || bifrostReq.Params == nil {
		t.Fatalf("ToBifrostResponsesRequest returned no params")
	}

	for attempt := 1; attempt <= 2; attempt++ {
		out, err := ToGeminiResponsesRequest(nil, bifrostReq)
		if err != nil {
			t.Fatalf("attempt %d: ToGeminiResponsesRequest error: %v", attempt, err)
		}
		var vertexSearch, ragStore, emptyRetrieval, searchRetrieval, codeExecution int
		for _, tool := range out.Tools {
			if tool.Retrieval != nil {
				switch {
				case tool.Retrieval.VertexAISearch != nil:
					if tool.Retrieval.VertexAISearch.Datastore != "projects/p/locations/global/collections/default_collection/dataStores/ds" {
						t.Fatalf("attempt %d: datastore = %q", attempt, tool.Retrieval.VertexAISearch.Datastore)
					}
					vertexSearch++
				case tool.Retrieval.VertexRAGStore != nil:
					ragStore++
				default:
					emptyRetrieval++
				}
			}
			if tool.GoogleSearchRetrieval != nil {
				cfg := tool.GoogleSearchRetrieval.DynamicRetrievalConfig
				if cfg == nil || cfg.Mode != "MODE_DYNAMIC" || cfg.DynamicThreshold == nil || *cfg.DynamicThreshold != threshold {
					t.Fatalf("attempt %d: googleSearchRetrieval config lost: %+v", attempt, cfg)
				}
				searchRetrieval++
			}
			if tool.CodeExecution != nil {
				codeExecution++
			}
		}
		if vertexSearch != 1 || ragStore != 1 || emptyRetrieval != 1 || searchRetrieval != 1 || codeExecution != 1 {
			t.Fatalf("attempt %d: tools = %+v, want vertexAiSearch, vertexRagStore, bare retrieval, googleSearchRetrieval and codeExecution each once", attempt, out.Tools)
		}
		for key := range out.GetExtraParams() {
			if strings.Contains(key, "tool") {
				t.Fatalf("attempt %d: carrier key %q leaked onto the wire", attempt, key)
			}
		}
	}
}

// A native tool's sub-fields Bifrost does not model (retrieval.dynamicRetrievalConfig is not
// a real retrieval field, so Google must be the one to reject it) used to be dropped by the
// typed copy, turning an invalid request into an ungrounded 200 with {"retrieval":{}}.
// Every native-only tool entry must reach the egress body exactly as the client sent it,
// including googleSearchRetrieval.dynamicRetrievalConfig, which Gemini does define.
func TestGenAINativeToolUnknownSubFieldsReachEgressUnchanged(t *testing.T) {
	retrieval := `{"dynamicRetrievalConfig":{"mode":"MODE_DYNAMIC","dynamicThreshold":0.7}}`
	searchRetrieval := `{"dynamicRetrievalConfig":{"mode":"MODE_DYNAMIC","dynamicThreshold":0.3},"futureKnob":{"z":1,"a":2}}`
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[` +
		`{"retrieval":` + retrieval + `},` +
		`{"googleSearchRetrieval":` + searchRetrieval + `},` +
		`{"urlContext":{"futureKnob":true}},` +
		`{"functionDeclarations":[{"name":"lookup","description":"look up"}]}]}`

	var in GeminiGenerationRequest
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		t.Fatalf("decode ingress body: %v", err)
	}
	in.Model = "vertex/gemini-2.5-flash"
	bifrostReq := in.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	if bifrostReq == nil || bifrostReq.Params == nil {
		t.Fatalf("ToBifrostResponsesRequest returned no params")
	}

	for attempt := 1; attempt <= 2; attempt++ {
		out, err := ToGeminiResponsesRequest(nil, bifrostReq)
		if err != nil {
			t.Fatalf("attempt %d: ToGeminiResponsesRequest error: %v", attempt, err)
		}
		wire, err := providerUtils.MarshalProviderRequest(out)
		if err != nil {
			t.Fatalf("attempt %d: marshal egress: %v", attempt, err)
		}
		var gotRetrieval, gotSearchRetrieval, gotURLContext, gotFunction string
		for _, tool := range gjson.GetBytes(wire, "tools").Array() {
			if v := tool.Get("retrieval"); v.Exists() {
				gotRetrieval = v.Raw
			}
			if v := tool.Get("googleSearchRetrieval"); v.Exists() {
				gotSearchRetrieval = v.Raw
			}
			if v := tool.Get("urlContext"); v.Exists() {
				gotURLContext = v.Raw
			}
			if v := tool.Get("functionDeclarations.0.name"); v.Exists() {
				gotFunction = v.String()
			}
		}
		if gotRetrieval != retrieval {
			t.Fatalf("attempt %d: retrieval = %s, want %s (body %s)", attempt, gotRetrieval, retrieval, wire)
		}
		if gotSearchRetrieval != searchRetrieval {
			t.Fatalf("attempt %d: googleSearchRetrieval = %s, want %s (body %s)", attempt, gotSearchRetrieval, searchRetrieval, wire)
		}
		if gotURLContext != `{"futureKnob":true}` {
			t.Fatalf("attempt %d: urlContext = %s, want {\"futureKnob\":true} (body %s)", attempt, gotURLContext, wire)
		}
		if gotFunction != "lookup" {
			t.Fatalf("attempt %d: function declaration lost (body %s)", attempt, wire)
		}
	}

	// The carrier must also survive a JSON round trip of ExtraParams (the in-memory slice is
	// not the only form it can arrive in). Decoding into interface{} already loses key order,
	// so this form is compared by value.
	carried, err := providerUtils.MarshalSorted(bifrostReq.Params.ExtraParams[geminiNativeToolsExtraParamKey])
	if err != nil {
		t.Fatalf("marshal carrier: %v", err)
	}
	var decoded interface{}
	if err := json.Unmarshal(carried, &decoded); err != nil {
		t.Fatalf("decode carrier: %v", err)
	}
	wire, err := providerUtils.MarshalSorted(extractGeminiNativeTools(decoded))
	if err != nil {
		t.Fatalf("marshal decoded carrier: %v", err)
	}
	var gotValue, wantValue interface{}
	if err := json.Unmarshal([]byte(gjson.GetBytes(wire, "0.retrieval").Raw), &gotValue); err != nil {
		t.Fatalf("JSON-decoded carrier lost retrieval: %s", wire)
	}
	if err := json.Unmarshal([]byte(retrieval), &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("JSON-decoded carrier retrieval = %v, want %v", gotValue, wantValue)
	}
}

// urlContextMetadata has no field in Bifrost's OpenAI-shaped Responses schema. A /genai
// generateContent answer routed through the Responses path came back with groundingMetadata
// but without candidates[0].urlContextMetadata, so a client could not see which URLs the
// urlContext tool fetched. It must survive Gemini -> Bifrost Responses -> GenAI, in memory
// and after the ProviderExtraFields have been through JSON.
func TestGeminiURLContextMetadataSurvivesResponsesRoundTrip(t *testing.T) {
	native := &GenerateContentResponse{
		ResponseID:   "resp-url",
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*Candidate{{
			Content:      &Content{Role: "model", Parts: []*Part{{Text: "The page is about cats."}}},
			FinishReason: FinishReasonStop,
			URLContextMetadata: &URLContextMetadata{URLMetadata: []*URLMetadata{
				{RetrievedURL: "https://example.com/cats", URLRetrievalStatus: "URL_RETRIEVAL_STATUS_SUCCESS"},
			}},
		}},
	}

	check := func(t *testing.T, bifrostResp *schemas.BifrostResponsesResponse) {
		t.Helper()
		out := ToGeminiResponsesResponse(bifrostResp)
		if out == nil || len(out.Candidates) == 0 {
			t.Fatalf("no candidates restored")
		}
		meta := out.Candidates[0].URLContextMetadata
		if meta == nil || len(meta.URLMetadata) != 1 {
			t.Fatalf("candidates[0].urlContextMetadata = %+v, want one entry", meta)
		}
		if meta.URLMetadata[0].RetrievedURL != "https://example.com/cats" || meta.URLMetadata[0].URLRetrievalStatus != "URL_RETRIEVAL_STATUS_SUCCESS" {
			t.Fatalf("urlMetadata = %+v", meta.URLMetadata[0])
		}
	}

	t.Run("in memory", func(t *testing.T) {
		check(t, native.ToResponsesBifrostResponsesResponse())
	})
	t.Run("json decoded extra fields", func(t *testing.T) {
		bifrostResp := native.ToResponsesBifrostResponsesResponse()
		raw, err := json.Marshal(bifrostResp.ProviderExtraFields)
		if err != nil {
			t.Fatalf("marshal extra fields: %v", err)
		}
		var decoded map[string]interface{}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("decode extra fields: %v", err)
		}
		bifrostResp.ProviderExtraFields = decoded
		check(t, bifrostResp)
	})
}

// executableCode and codeExecutionResult arrive as two sibling parts. They must land as
// one structured code_interpreter_call carrying code and outputs, not as prose text —
// that is the shape OpenAI and Anthropic already produce.
func TestGeminiCodeExecutionPartsBecomeCodeInterpreterCall(t *testing.T) {
	out := convertGeminiCandidatesToResponsesOutput([]*Candidate{
		{Content: &Content{Role: "model", Parts: []*Part{
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "print(6*7)"}},
			{CodeExecutionResult: &CodeExecutionResult{Outcome: OutcomeOK, Output: "42\n"}},
		}}},
	}, "msg_test")

	var calls []schemas.ResponsesMessage
	for _, msg := range out {
		if msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeCodeInterpreterCall {
			calls = append(calls, msg)
		}
	}
	if len(calls) != 1 {
		t.Fatalf("code_interpreter_call count = %d, want 1 (output: %+v)", len(calls), out)
	}
	if calls[0].ResponsesToolMessage == nil {
		t.Fatalf("call carries no tool message: %+v", calls[0])
	}
	ci := calls[0].ResponsesToolMessage.ResponsesCodeInterpreterToolCall
	if ci == nil || ci.Code == nil || *ci.Code != "print(6*7)" {
		t.Fatalf("code = %+v, want print(6*7)", ci)
	}
	if len(ci.Outputs) != 1 || ci.Outputs[0].ResponsesCodeInterpreterOutputLogs == nil ||
		ci.Outputs[0].ResponsesCodeInterpreterOutputLogs.Logs != "42\n" {
		t.Fatalf("outputs = %+v, want one logs output of %q", ci.Outputs, "42\n")
	}
}

// A failed run keeps its raw output and carries the outcome on the item status, on every
// path that builds the call; replay reads the status back rather than the log text.
func TestGeminiCodeExecutionFailureKeepsOutput(t *testing.T) {
	failed := &CodeExecutionResult{Outcome: OutcomeFailed, Output: "ZeroDivisionError"}
	assertFailedCall := func(t *testing.T, msg *schemas.ResponsesMessage) {
		t.Helper()
		if msg == nil || msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.ResponsesCodeInterpreterToolCall == nil {
			t.Fatalf("not a code_interpreter_call: %+v", msg)
		}
		if msg.Status == nil || *msg.Status != "failed" {
			t.Fatalf("status = %v, want failed", msg.Status)
		}
		ci := msg.ResponsesToolMessage.ResponsesCodeInterpreterToolCall
		if len(ci.Outputs) != 1 || ci.Outputs[0].ResponsesCodeInterpreterOutputLogs == nil ||
			ci.Outputs[0].ResponsesCodeInterpreterOutputLogs.Logs != "ZeroDivisionError" {
			t.Fatalf("outputs = %+v, want the raw output", ci.Outputs)
		}
	}

	t.Run("attached to its code", func(t *testing.T) {
		out := convertGeminiCandidatesToResponsesOutput([]*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "1/0"}},
			{CodeExecutionResult: failed},
		}}}}, "msg_test")
		assertFailedCall(t, &out[len(out)-1])
	})

	t.Run("constructed without code", func(t *testing.T) {
		out := convertGeminiCandidatesToResponsesOutput([]*Candidate{{Content: &Content{Role: "model", Parts: []*Part{{CodeExecutionResult: failed}}}}}, "msg_test")
		assertFailedCall(t, &out[len(out)-1])
	})

	t.Run("streamed", func(t *testing.T) {
		state := &GeminiResponsesStreamState{}
		state.flush()
		events, bErr := (&GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "1/0"}},
			{CodeExecutionResult: failed},
		}}}}}).ToBifrostResponsesStream(0, state)
		if bErr != nil {
			t.Fatalf("stream: %v", bErr)
		}
		var done *schemas.ResponsesMessage
		for _, ev := range events {
			if ev.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && ev.Item != nil && ev.Item.Type != nil &&
				*ev.Item.Type == schemas.ResponsesMessageTypeCodeInterpreterCall {
				done = ev.Item
			}
		}
		assertFailedCall(t, done)
	})

	call := func(code *string, status, logs string) *schemas.ResponsesMessage {
		return &schemas.ResponsesMessage{
			Type:   schemas.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
			Status: schemas.Ptr(status),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{ResponsesCodeInterpreterToolCall: &schemas.ResponsesCodeInterpreterToolCall{
				Code:    code,
				Outputs: []schemas.ResponsesCodeInterpreterOutput{{ResponsesCodeInterpreterOutputLogs: &schemas.ResponsesCodeInterpreterOutputLogs{Type: "logs", Logs: logs}}},
			}},
		}
	}

	t.Run("replay reads the status, not the log text", func(t *testing.T) {
		parts := geminiPartsFromCodeInterpreterCall(call(schemas.Ptr("print('Error: none')"), "completed", "Error: none\n"))
		if len(parts) != 2 || parts[1].CodeExecutionResult == nil ||
			*parts[1].CodeExecutionResult != (CodeExecutionResult{Outcome: OutcomeOK, Output: "Error: none\n"}) {
			t.Fatalf("a successful run printing Error: was misread: %+v", parts)
		}
		parts = geminiPartsFromCodeInterpreterCall(call(schemas.Ptr("1/0"), "failed", "ZeroDivisionError"))
		if len(parts) != 2 || parts[1].CodeExecutionResult == nil ||
			*parts[1].CodeExecutionResult != (CodeExecutionResult{Outcome: OutcomeFailed, Output: "ZeroDivisionError"}) {
			t.Fatalf("failed run not replayed as OUTCOME_FAILED: %+v", parts)
		}
	})

	t.Run("a silent successful run keeps its result", func(t *testing.T) {
		resp := &GenerateContentResponse{ModelVersion: "gemini-2.5-flash", Candidates: []*Candidate{{FinishReason: FinishReasonStop, Content: &Content{Role: "model", Parts: []*Part{
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "x = 1"}},
			{CodeExecutionResult: &CodeExecutionResult{Outcome: OutcomeOK}},
		}}}}}
		br := resp.ToResponsesBifrostResponsesResponse()
		want := CodeExecutionResult{Outcome: OutcomeOK}
		if parts := geminiPartsFromCodeInterpreterCall(&br.Output[0]); len(parts) != 2 || parts[1].CodeExecutionResult == nil || *parts[1].CodeExecutionResult != want {
			t.Fatalf("replay lost the empty result: %+v", parts)
		}
		if parts := ToGeminiResponsesResponse(br).Candidates[0].Content.Parts; len(parts) != 2 || parts[1].CodeExecutionResult == nil || *parts[1].CodeExecutionResult != want {
			t.Fatalf("GenAI response lost the empty result: %+v", parts)
		}
	})

	t.Run("a call without outputs replays as code only", func(t *testing.T) {
		msg := call(schemas.Ptr("x = 1"), "completed", "")
		msg.ResponsesToolMessage.ResponsesCodeInterpreterToolCall.Outputs = nil
		if parts := geminiPartsFromCodeInterpreterCall(msg); len(parts) != 1 || parts[0].ExecutableCode == nil {
			t.Fatalf("want only the code, got %+v", parts)
		}
	})

	t.Run("a failed result without code is replayed as prefixed text", func(t *testing.T) {
		parts := geminiPartsFromCodeInterpreterCall(call(nil, "failed", "ZeroDivisionError"))
		if len(parts) != 1 || parts[0].Text != "Error: ZeroDivisionError" {
			t.Fatalf("want the prefixed text, got %+v", parts)
		}
	})

	t.Run("anthropic renders the failure as stderr", func(t *testing.T) {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		br := (&GenerateContentResponse{ModelVersion: "gemini-2.5-flash", Candidates: []*Candidate{{FinishReason: FinishReasonStop, Content: &Content{Role: "model", Parts: []*Part{
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "1/0"}},
			{CodeExecutionResult: failed},
		}}}}}).ToResponsesBifrostResponsesResponse()
		var result *anthropic.AnthropicContentBlock
		blocks := anthropic.ToAnthropicResponsesResponse(ctx, br).Content
		for i := range blocks {
			if blocks[i].Type == anthropic.AnthropicContentBlockTypeCodeExecutionToolResult {
				result = &blocks[i]
			}
		}
		if result == nil || result.Content == nil || result.Content.ContentObj == nil {
			b, _ := schemas.Marshal(blocks)
			t.Fatalf("no code_execution_tool_result content: %s", b)
		}
		inner := result.Content.ContentObj
		if inner.Stderr == nil || *inner.Stderr != "ZeroDivisionError" || inner.Stdout != nil || inner.ReturnCode == nil || *inner.ReturnCode == 0 {
			b, _ := schemas.Marshal(inner)
			t.Fatalf("want stderr ZeroDivisionError with a non-zero return code, got %s", b)
		}
	})
}

// Streaming previously dropped both parts on the floor, so a streamed code execution
// reached the client as nothing at all.
// A code_interpreter_call replayed as input must reach Gemini as the executableCode and
// codeExecutionResult parts it came from; it carries no content, so it used to be dropped.
func TestGeminiCodeInterpreterCallReplaysAsCodeParts(t *testing.T) {
	user := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(text)}}
	}
	replay := func(t *testing.T, call schemas.ResponsesMessage) []*Part {
		contents, _, err := convertResponsesMessagesToGeminiContents([]schemas.ResponsesMessage{user("run it"), call, user("what did it print?")}, "gemini-2.5-flash", schemas.Gemini)
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		if len(contents) != 3 || contents[1].Role != "model" {
			t.Fatalf("want user, model, user; got %+v", contents)
		}
		return contents[1].Parts
	}

	t.Run("round trip of a Gemini response", func(t *testing.T) {
		resp := &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "print(6*7)"}},
			{CodeExecutionResult: &CodeExecutionResult{Outcome: OutcomeOK, Output: "42\n"}},
		}}}}}
		output := resp.ToResponsesBifrostResponsesResponse().Output
		if len(output) != 1 {
			t.Fatalf("want one code_interpreter_call, got %+v", output)
		}
		parts := replay(t, output[0])
		if len(parts) != 2 || parts[0].ExecutableCode == nil || parts[0].ExecutableCode.Code != "print(6*7)" ||
			parts[1].CodeExecutionResult == nil || *parts[1].CodeExecutionResult != (CodeExecutionResult{Outcome: OutcomeOK, Output: "42\n"}) {
			t.Fatalf("code parts not rebuilt: %+v", parts)
		}
	})

	t.Run("failed run keeps its outcome", func(t *testing.T) {
		resp := &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "1/0"}},
			{CodeExecutionResult: &CodeExecutionResult{Outcome: OutcomeFailed, Output: "ZeroDivisionError"}},
		}}}}}
		parts := replay(t, resp.ToResponsesBifrostResponsesResponse().Output[0])
		if len(parts) != 2 || parts[1].CodeExecutionResult == nil ||
			*parts[1].CodeExecutionResult != (CodeExecutionResult{Outcome: OutcomeFailed, Output: "ZeroDivisionError"}) {
			t.Fatalf("failed result not rebuilt: %+v", parts)
		}
	})

	t.Run("OpenAI-shaped call without a role", func(t *testing.T) {
		call := schemas.ResponsesMessage{
			Type:   schemas.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
			Status: schemas.Ptr("completed"),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{ResponsesCodeInterpreterToolCall: &schemas.ResponsesCodeInterpreterToolCall{
				Code:        schemas.Ptr("print('a7c3e91f')"),
				ContainerID: "cntr_1",
				Outputs:     []schemas.ResponsesCodeInterpreterOutput{{ResponsesCodeInterpreterOutputLogs: &schemas.ResponsesCodeInterpreterOutputLogs{Type: "logs", Logs: "a7c3e91f\n"}}},
			}},
		}
		parts := replay(t, call)
		if len(parts) != 2 || parts[1].CodeExecutionResult == nil || parts[1].CodeExecutionResult.Output != "a7c3e91f\n" {
			t.Fatalf("OpenAI call not rebuilt: %+v", parts)
		}
	})
}

// The GenAI and Anthropic integrations convert Gemini's code execution through Responses
// items and back; each direction must keep the code and its result.
func TestGeminiCodeExecutionThroughIntegrations(t *testing.T) {
	codeParts := []*Part{
		{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "print(6*7)"}},
		{CodeExecutionResult: &CodeExecutionResult{Outcome: OutcomeOK, Output: "42\n"}},
	}
	parts := append(append([]*Part{{Text: "I'll compute it."}}, codeParts...), &Part{Text: "The answer is 42."})
	response := func(parts []*Part) *schemas.BifrostResponsesResponse {
		return (&GenerateContentResponse{ModelVersion: "gemini-2.5-flash", Candidates: []*Candidate{{
			FinishReason: FinishReasonStop, Content: &Content{Role: "model", Parts: parts},
		}}}).ToResponsesBifrostResponsesResponse()
	}
	countCode := func(parts []*Part) (code, result int) {
		for _, p := range parts {
			if p.ExecutableCode != nil {
				code++
			}
			if p.CodeExecutionResult != nil {
				result++
			}
		}
		return code, result
	}

	t.Run("genai non-streaming keeps the code parts", func(t *testing.T) {
		out := ToGeminiResponsesResponse(response(parts)).Candidates[0].Content.Parts
		if len(out) != 4 || out[1].ExecutableCode == nil || out[1].ExecutableCode.Code != "print(6*7)" ||
			out[2].CodeExecutionResult == nil || out[2].CodeExecutionResult.Output != "42\n" {
			t.Fatalf("want text, executableCode, codeExecutionResult, text; got %+v", out)
		}
	})

	t.Run("genai non-streaming with web search does not duplicate them", func(t *testing.T) {
		searched := append([]*Part{
			{ToolCall: &ToolCall{ToolType: "GOOGLE_SEARCH_WEB", ID: "s1"}},
			{ToolResponse: &ToolResponse{ToolType: "GOOGLE_SEARCH_WEB", ID: "s1"}},
		}, parts...)
		out := ToGeminiResponsesResponse(response(searched)).Candidates[0].Content.Parts
		if code, result := countCode(out); code != 1 || result != 1 {
			t.Fatalf("want one executableCode and one codeExecutionResult, got %d and %d: %+v", code, result, out)
		}
	})

	t.Run("genai streaming emits the code parts when the call closes", func(t *testing.T) {
		state := &GeminiResponsesStreamState{}
		state.flush()
		events, bErr := (&GenerateContentResponse{ModelVersion: "gemini-2.5-flash", Candidates: []*Candidate{{
			Content: &Content{Role: "model", Parts: codeParts},
		}}}).ToBifrostResponsesStream(0, state)
		if bErr != nil {
			t.Fatalf("ToBifrostResponsesStream: %v", bErr)
		}
		out := NewBifrostToGeminiStreamState()
		var streamed []*Part
		for _, ev := range events {
			if g := ToGeminiResponsesStreamResponse(ev, out); g != nil && len(g.Candidates) > 0 && g.Candidates[0].Content != nil {
				streamed = append(streamed, g.Candidates[0].Content.Parts...)
			}
		}
		if code, result := countCode(streamed); code != 1 || result != 1 {
			t.Fatalf("want the code and result streamed once each, got %d and %d: %+v", code, result, streamed)
		}
	})

	t.Run("genai request replays native code parts", func(t *testing.T) {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		req := (&GeminiGenerationRequest{Model: "gemini-2.5-flash", Contents: []Content{
			{Role: "user", Parts: []*Part{{Text: "compute 6*7"}}},
			{Role: "model", Parts: codeParts},
			{Role: "user", Parts: []*Part{{Text: "what did it print?"}}},
		}}).ToBifrostResponsesRequest(ctx)
		contents, _, err := convertResponsesMessagesToGeminiContents(req.Input, "gemini-2.5-flash", schemas.Gemini)
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		if len(contents) != 3 {
			t.Fatalf("want user, model, user; got %+v", contents)
		}
		if code, result := countCode(contents[1].Parts); code != 1 || result != 1 {
			t.Fatalf("code parts lost on the way to Gemini: %+v", contents[1].Parts)
		}
	})

	t.Run("anthropic non-streaming renders code_execution blocks", func(t *testing.T) {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		blocks := anthropic.ToAnthropicResponsesResponse(ctx, response(parts)).Content
		var use, result *anthropic.AnthropicContentBlock
		for i := range blocks {
			switch blocks[i].Type {
			case anthropic.AnthropicContentBlockTypeServerToolUse:
				use = &blocks[i]
			case anthropic.AnthropicContentBlockTypeCodeExecutionToolResult:
				result = &blocks[i]
			}
		}
		if use == nil || result == nil || result.ToolUseID == nil || use.ID == nil || *result.ToolUseID != *use.ID {
			t.Fatalf("want a server_tool_use and its code_execution_tool_result, got %+v", blocks)
		}
		if b, _ := schemas.Marshal(blocks); !strings.Contains(string(b), `print(6*7)`) || !strings.Contains(string(b), `42\n`) {
			t.Fatalf("code or stdout missing: %s", b)
		}
	})
}

func TestGeminiResponsesStreamEmitsCodeInterpreterCall(t *testing.T) {
	state := &GeminiResponsesStreamState{}
	state.flush()
	chunk := &GenerateContentResponse{
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "print(6*7)"}},
			{CodeExecutionResult: &CodeExecutionResult{Outcome: OutcomeOK, Output: "42\n"}},
		}}}},
	}
	events, bErr := chunk.ToBifrostResponsesStream(0, state)
	if bErr != nil {
		t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
	}

	var added, done *schemas.BifrostResponsesStreamResponse
	for _, event := range events {
		if event.Item == nil || event.Item.Type == nil ||
			*event.Item.Type != schemas.ResponsesMessageTypeCodeInterpreterCall {
			continue
		}
		switch event.Type {
		case schemas.ResponsesStreamResponseTypeOutputItemAdded:
			added = event
		case schemas.ResponsesStreamResponseTypeOutputItemDone:
			done = event
		}
	}
	if added == nil || done == nil {
		t.Fatalf("want an added and a done code_interpreter_call event, got %d events", len(events))
	}
	if added.ItemID == nil || done.ItemID == nil || *added.ItemID != *done.ItemID {
		t.Fatalf("item IDs differ between added and done: %v / %v", added.ItemID, done.ItemID)
	}
	// The call is announced while Google is still running it; only the close knows the outcome.
	if added.Item.Status == nil || *added.Item.Status != "in_progress" {
		t.Fatalf("added status = %v, want in_progress", added.Item.Status)
	}
	if done.Item.Status == nil || *done.Item.Status != "completed" {
		t.Fatalf("done status = %v, want completed", done.Item.Status)
	}
	ci := done.Item.ResponsesToolMessage.ResponsesCodeInterpreterToolCall
	if ci.Code == nil || *ci.Code != "print(6*7)" {
		t.Fatalf("code = %+v, want print(6*7)", ci.Code)
	}
	if len(ci.Outputs) != 1 || ci.Outputs[0].ResponsesCodeInterpreterOutputLogs.Logs != "42\n" {
		t.Fatalf("outputs = %+v, want one logs output", ci.Outputs)
	}
	// The closed item must also reach response.completed's Output array.
	if state.OutputItems[*done.OutputIndex] == nil {
		t.Fatalf("closed call was not recorded for response.completed")
	}
}

// Text after code execution opens a new message item; writing it onto the
// closed first one drops the answer from response.completed.
func TestGeminiResponsesStreamTextAfterCodeExecutionOpensNewItem(t *testing.T) {
	state := &GeminiResponsesStreamState{}
	state.flush()
	chunks := []*GenerateContentResponse{
		{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{{Text: "Let me compute that."}}}}}},
		{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "print(6*7)"}},
			{CodeExecutionResult: &CodeExecutionResult{Outcome: OutcomeOK, Output: "42\n"}},
		}}}}},
		{Candidates: []*Candidate{{
			Content:      &Content{Role: "model", Parts: []*Part{{Text: "The answer is 42."}}},
			FinishReason: FinishReasonStop,
		}}},
	}
	var events []*schemas.BifrostResponsesStreamResponse
	for _, chunk := range chunks {
		chunk.ModelVersion = "gemini-2.5-flash"
		out, bErr := chunk.ToBifrostResponsesStream(len(events), state)
		if bErr != nil {
			t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
		}
		events = append(events, out...)
	}

	closed := map[int]bool{}
	var completed *schemas.BifrostResponsesStreamResponse
	for _, event := range events {
		switch event.Type {
		case schemas.ResponsesStreamResponseTypeOutputItemDone:
			closed[*event.OutputIndex] = true
		case schemas.ResponsesStreamResponseTypeOutputTextDelta:
			if closed[*event.OutputIndex] {
				t.Fatalf("delta %q targets output_index %d, which is already done", *event.Delta, *event.OutputIndex)
			}
		case schemas.ResponsesStreamResponseTypeCompleted:
			completed = event
		}
	}
	if completed == nil || completed.Response == nil {
		t.Fatalf("no response.completed among %d events", len(events))
	}
	output := completed.Response.Output
	if len(output) != 3 {
		t.Fatalf("response.completed has %d output items, want message, code_interpreter_call, message", len(output))
	}
	last := output[2]
	if last.Type == nil || *last.Type != schemas.ResponsesMessageTypeMessage || last.Content == nil ||
		len(last.Content.ContentBlocks) == 0 || last.Content.ContentBlocks[0].Text == nil ||
		*last.Content.ContentBlocks[0].Text != "The answer is 42." {
		t.Fatalf("last output item = %+v, want the answer message", last)
	}
}

// A stream that ends after the code but before its result must still close the item,
// or the client is left with an item that never completes.
func TestGeminiResponsesStreamClosesDanglingCodeInterpreterCall(t *testing.T) {
	state := &GeminiResponsesStreamState{}
	state.flush()
	chunk := &GenerateContentResponse{
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*Candidate{{
			Content:      &Content{Role: "model", Parts: []*Part{{ExecutableCode: &ExecutableCode{Code: "print(1)"}}}},
			FinishReason: FinishReasonStop,
		}},
	}
	events, bErr := chunk.ToBifrostResponsesStream(0, state)
	if bErr != nil {
		t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
	}
	for _, event := range events {
		if event.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && event.Item != nil &&
			event.Item.Type != nil && *event.Item.Type == schemas.ResponsesMessageTypeCodeInterpreterCall {
			return
		}
	}
	t.Fatalf("dangling code_interpreter_call was never closed (%d events)", len(events))
}

// BenchmarkGenAIToolsResponsesEgress measures a /genai request with tools decoded, carried
// through the Responses path and marshalled for the provider: "function" is the common case
// that must not pay for native-tool fidelity, "native" carries retrieval/urlContext entries.
func BenchmarkGenAIToolsResponsesEgress(b *testing.B) {
	bodies := map[string][]byte{
		"function": []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"lookup","description":"look up","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]}]}`),
		"native":   []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"retrieval":{"vertexAiSearch":{"datastore":"projects/p/locations/global/collections/default_collection/dataStores/ds"}}},{"googleSearchRetrieval":{"dynamicRetrievalConfig":{"mode":"MODE_DYNAMIC","dynamicThreshold":0.3}}},{"urlContext":{}}]}`),
	}
	for _, name := range []string{"function", "native"} {
		body := bodies[name]
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var in GeminiGenerationRequest
				if err := sonic.Unmarshal(body, &in); err != nil {
					b.Fatal(err)
				}
				in.Model = "gemini-2.5-flash"
				bifrostReq := in.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
				out, err := ToGeminiResponsesRequest(nil, bifrostReq)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := providerUtils.MarshalProviderRequest(out); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkGeminiResponsesResponseRoundTrip measures Gemini -> Bifrost Responses -> GenAI for
// a plain answer (common case) and one carrying urlContextMetadata.
func BenchmarkGeminiResponsesResponseRoundTrip(b *testing.B) {
	plain := &GenerateContentResponse{
		ResponseID:   "resp",
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*Candidate{{
			Content:      &Content{Role: "model", Parts: []*Part{{Text: "hello"}}},
			FinishReason: FinishReasonStop,
		}},
	}
	withURL := &GenerateContentResponse{
		ResponseID:   "resp",
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*Candidate{{
			Content:      &Content{Role: "model", Parts: []*Part{{Text: "hello"}}},
			FinishReason: FinishReasonStop,
			URLContextMetadata: &URLContextMetadata{URLMetadata: []*URLMetadata{
				{RetrievedURL: "https://example.com", URLRetrievalStatus: "URL_RETRIEVAL_STATUS_SUCCESS"},
			}},
		}},
	}
	for name, resp := range map[string]*GenerateContentResponse{"plain": plain, "urlContext": withURL} {
		resp := resp
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = ToGeminiResponsesResponse(resp.ToResponsesBifrostResponsesResponse())
			}
		})
	}
}

// response.function_call_arguments.done is {type, sequence_number, item_id, output_index,
// arguments}. It used to carry a partial item with no type, and strict Responses clients
// (opencode v2) validate item.type on every event, so every Gemini tool turn aborted. The
// genai and anthropic subtests pin that the reverse converters still recover each call
// from output_item.added once the done event stops carrying it.
func TestGeminiResponsesStreamFunctionCallArgumentsDoneShape(t *testing.T) {
	sig := []byte("gemini-thought-signature")
	state := &GeminiResponsesStreamState{}
	state.flush()
	events, bErr := (&GenerateContentResponse{ModelVersion: "gemini-3-flash-preview", Candidates: []*Candidate{{
		Content: &Content{Role: "model", Parts: []*Part{
			{Text: "Writing the probe."},
			{FunctionCall: &FunctionCall{ID: "call_a", Name: "write_file", Args: json.RawMessage(`{"path":"/tmp/probe.txt","content":"OK"}`)}, ThoughtSignature: sig},
			{FunctionCall: &FunctionCall{ID: "call_b", Name: "read_file", Args: json.RawMessage(`{"path":"/tmp/probe.txt"}`)}},
		}},
		FinishReason: FinishReasonStop,
	}}}).ToBifrostResponsesStream(0, state)
	if bErr != nil {
		t.Fatalf("ToBifrostResponsesStream: %v", bErr)
	}
	wantArgs := []string{`{"path":"/tmp/probe.txt","content":"OK"}`, `{"path":"/tmp/probe.txt"}`}

	// /v1/responses marshals the event as is; /openai/v1/responses marshals WithDefaults().
	for route, render := range map[string]func(*schemas.BifrostResponsesStreamResponse) *schemas.BifrostResponsesStreamResponse{
		"v1 responses":        func(ev *schemas.BifrostResponsesStreamResponse) *schemas.BifrostResponsesStreamResponse { return ev },
		"openai v1 responses": (*schemas.BifrostResponsesStreamResponse).WithDefaults,
	} {
		t.Run(route, func(t *testing.T) {
			addedIDs := map[int64]string{}
			var doneArgs []string
			for _, ev := range events {
				wire, err := schemas.Marshal(render(ev))
				if err != nil {
					t.Fatalf("marshal %s: %v", ev.Type, err)
				}
				if item := gjson.GetBytes(wire, "item"); item.Exists() && (item.Get("type").Type != gjson.String || item.Get("type").Str == "") {
					t.Fatalf("%s carries an item without a string type: %s", ev.Type, wire)
				}
				if ev.Type == schemas.ResponsesStreamResponseTypeOutputItemAdded && gjson.GetBytes(wire, "item.type").Str == "function_call" {
					addedIDs[gjson.GetBytes(wire, "output_index").Int()] = gjson.GetBytes(wire, "item.id").Str
				}
				if ev.Type != schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone {
					continue
				}
				if gjson.GetBytes(wire, "item").Exists() {
					t.Fatalf("function_call_arguments.done must not carry an item: %s", wire)
				}
				index := gjson.GetBytes(wire, "output_index")
				if !index.Exists() || gjson.GetBytes(wire, "item_id").Str == "" || gjson.GetBytes(wire, "item_id").Str != addedIDs[index.Int()] {
					t.Fatalf("done event does not point at its output_item.added (%v): %s", addedIDs, wire)
				}
				doneArgs = append(doneArgs, gjson.GetBytes(wire, "arguments").Str)
			}
			if !reflect.DeepEqual(doneArgs, wantArgs) {
				t.Fatalf("done arguments = %q, want %q", doneArgs, wantArgs)
			}
		})
	}

	t.Run("genai", func(t *testing.T) {
		out := NewBifrostToGeminiStreamState()
		var calls []*Part
		for _, ev := range events {
			g := ToGeminiResponsesStreamResponse(ev, out)
			if g == nil || len(g.Candidates) == 0 || g.Candidates[0].Content == nil {
				continue
			}
			for _, p := range g.Candidates[0].Content.Parts {
				if p.FunctionCall != nil {
					calls = append(calls, p)
				}
			}
		}
		if len(calls) != 2 {
			t.Fatalf("want two functionCall parts, got %+v", calls)
		}
		for i, want := range []struct {
			name, id string
			sig      []byte
		}{{"write_file", "call_a", sig}, {"read_file", "call_b", nil}} {
			fc := calls[i].FunctionCall
			if fc.Name != want.name || !strings.HasPrefix(fc.ID, want.id) || string(fc.Args) != wantArgs[i] {
				t.Fatalf("call %d = %s %s %s, want %s %s… %s", i, fc.Name, fc.ID, fc.Args, want.name, want.id, wantArgs[i])
			}
			if !bytes.Equal(calls[i].ThoughtSignature, want.sig) {
				t.Fatalf("call %d thoughtSignature = %q, want %q", i, calls[i].ThoughtSignature, want.sig)
			}
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		names := map[int]string{}
		inputs := map[int]string{}
		var order []int
		for _, ev := range events {
			for _, out := range anthropic.ToAnthropicResponsesStreamResponse(ctx, ev) {
				if out.Index == nil {
					continue
				}
				if out.ContentBlock != nil && out.ContentBlock.Type == anthropic.AnthropicContentBlockTypeToolUse && out.ContentBlock.Name != nil {
					names[*out.Index] = *out.ContentBlock.Name
					order = append(order, *out.Index)
				}
				if out.Delta != nil && out.Delta.PartialJSON != nil {
					inputs[*out.Index] += *out.Delta.PartialJSON
				}
			}
		}
		if len(order) != 2 {
			t.Fatalf("want two tool_use blocks, got %v", names)
		}
		for i, want := range []string{"write_file", "read_file"} {
			if names[order[i]] != want || inputs[order[i]] != wantArgs[i] {
				t.Fatalf("tool_use %d = %s %s, want %s %s", i, names[order[i]], inputs[order[i]], want, wantArgs[i])
			}
		}
	})
}

// geminiSignedFunctionCallFixture is one candidate holding a signed function call with argsLen
// bytes of argument text and an unsigned one after it.
func geminiSignedFunctionCallFixture(sig []byte, argsLen int) (*GenerateContentResponse, []string) {
	args := []string{`{"content":"` + strings.Repeat("x", argsLen) + `"}`, `{"path":"/tmp/probe.txt"}`}
	return &GenerateContentResponse{ModelVersion: "gemini-3-flash-preview", Candidates: []*Candidate{{
		Content: &Content{Role: "model", Parts: []*Part{
			{FunctionCall: &FunctionCall{ID: "call_a", Name: "write_file", Args: json.RawMessage(args[0])}, ThoughtSignature: sig},
			{FunctionCall: &FunctionCall{ID: "call_b", Name: "read_file", Args: json.RawMessage(args[1])}},
		}},
		FinishReason: FinishReasonStop,
	}}}, args
}

// Gemini returns each functionCall whole, so the Responses stream carries its arguments in a
// single function_call_arguments.delta. Every event of the item names it by an fc_ item id;
// the thought signature rides only in the reasoning item ahead of the call, so the size of each
// call event does not grow with the signature, and replaying the items hands Gemini the signature.
func TestGeminiResponsesStreamFunctionCallSingleDeltaAndShortItemID(t *testing.T) {
	sig := bytes.Repeat([]byte{0xA5}, 45*1024)
	resp, wantArgs := geminiSignedFunctionCallFixture(sig, 40*1024)
	state := &GeminiResponsesStreamState{}
	state.flush()
	events, bErr := resp.ToBifrostResponsesStream(0, state)
	require.Nil(t, bErr)

	itemIDs := map[int]string{}
	var order []int
	deltas := map[int][]string{}
	var doneItems, replayItems []*schemas.ResponsesMessage
	var deltaBytes int
	for _, ev := range events {
		if ev.OutputIndex == nil {
			continue
		}
		idx := *ev.OutputIndex
		switch ev.Type {
		case schemas.ResponsesStreamResponseTypeOutputItemAdded:
			if ev.Item == nil || ev.Item.Type == nil || *ev.Item.Type != schemas.ResponsesMessageTypeFunctionCall {
				continue
			}
			require.NotNil(t, ev.Item.ID)
			itemIDs[idx] = *ev.Item.ID
			order = append(order, idx)
		case schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta:
			require.NotNil(t, ev.Delta)
			deltas[idx] = append(deltas[idx], *ev.Delta)
			wire, err := schemas.Marshal(ev)
			require.NoError(t, err)
			deltaBytes += len(wire)
		case schemas.ResponsesStreamResponseTypeOutputItemDone:
			if ev.Item != nil {
				replayItems = append(replayItems, ev.Item)
			}
			if ev.Item != nil && ev.Item.Type != nil && *ev.Item.Type == schemas.ResponsesMessageTypeFunctionCall {
				doneItems = append(doneItems, ev.Item)
			}
		}
		if id, ok := itemIDs[idx]; ok {
			require.NotNil(t, ev.ItemID, "%s carries no item_id", ev.Type)
			assert.Equal(t, id, *ev.ItemID, "%s item_id differs from its output_item.added", ev.Type)
		}
	}

	require.Len(t, itemIDs, 2)
	for idx, id := range itemIDs {
		assert.True(t, strings.HasPrefix(id, "fc_"), "item id %.40q… is not an fc_ id", id)
		assert.LessOrEqual(t, len(id), 64, "item id is %d bytes", len(id))
		assert.False(t, strings.Contains(id, thoughtSignatureSeparator), "item id %.40q… carries the thought signature", id)
		assert.Equal(t, 1, len(deltas[idx]), "output %d: want the whole arguments in one delta", idx)
	}
	assert.Less(t, deltaBytes, 2*len(wantArgs[0]), "delta events total %d bytes for %d bytes of arguments", deltaBytes, len(wantArgs[0]))

	require.Len(t, doneItems, 2)
	for i, wantCallID := range []string{"call_a", "call_b"} {
		tm := doneItems[i].ResponsesToolMessage
		require.NotNil(t, tm)
		require.NotNil(t, tm.CallID)
		require.NotNil(t, tm.Arguments)
		assert.Equal(t, wantCallID, *tm.CallID)
		assert.Equal(t, wantArgs[i], *tm.Arguments)
		assert.Equal(t, wantArgs[i], strings.Join(deltas[order[i]], ""))
	}

	// Replaying the streamed items sends the signature back on its functionCall part.
	input := make([]schemas.ResponsesMessage, 0, len(replayItems))
	for _, item := range replayItems {
		input = append(input, *item)
	}
	out, err := ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{Provider: schemas.Gemini, Model: "gemini-3-flash-preview", Input: input})
	require.NoError(t, err)
	var calls []*Part
	for _, content := range out.Contents {
		for _, p := range content.Parts {
			if p.FunctionCall != nil {
				calls = append(calls, p)
			}
		}
	}
	require.Len(t, calls, 2)
	assert.Equal(t, sig, calls[0].ThoughtSignature)
}

// BenchmarkGeminiResponsesStreamFunctionCall measures converting a candidate with a signed
// function call (2 KiB signature, 4 KiB arguments) and an unsigned one into Responses stream
// events and marshaling them as the transport does.
func BenchmarkGeminiResponsesStreamFunctionCall(b *testing.B) {
	resp, _ := geminiSignedFunctionCallFixture(bytes.Repeat([]byte{0xA5}, 2048), 4096)
	state := &GeminiResponsesStreamState{}
	b.ReportAllocs()
	for b.Loop() {
		state.flush()
		events, bErr := resp.ToBifrostResponsesStream(0, state)
		if bErr != nil {
			b.Fatal(bErr)
		}
		for _, ev := range events {
			if _, err := schemas.Marshal(ev); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// A native tool decoded from a request re-emits its ingress bytes, so an edit to a typed
// field after decoding does not reach the wire until raw is cleared (the nativeToolJSON
// contract); a value whose raw is cleared marshals from its fields again.
func TestNativeToolRawBytesWinUntilCleared(t *testing.T) {
	var r Retrieval
	if err := json.Unmarshal([]byte(`{"vertexAiSearch":{"datastore":"projects/p/ds/original"}}`), &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	r.VertexAISearch.Datastore = "projects/p/ds/edited"

	withRaw, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal with raw: %v", err)
	}
	if !strings.Contains(string(withRaw), "original") || strings.Contains(string(withRaw), "edited") {
		t.Fatalf("a decoded tool must re-emit its ingress bytes while raw is set: %s", withRaw)
	}

	r.raw = nil
	rebuilt, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal after clearing raw: %v", err)
	}
	if !strings.Contains(string(rebuilt), "edited") || strings.Contains(string(rebuilt), "original") {
		t.Fatalf("clearing raw must marshal from the typed fields: %s", rebuilt)
	}
}

// TestToGeminiResponsesRequest_InstructionsLeadSystemInput: top-level instructions and
// system/developer input both reach systemInstruction, instructions first (OpenAI places
// instructions ahead of input). Previously instructions were dropped whenever the input
// carried system content.
func TestToGeminiResponsesRequest_InstructionsLeadSystemInput(t *testing.T) {
	user := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
	}
	developer := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("DEVELOPER_MUST_SURVIVE")},
	}

	tests := []struct {
		name         string
		instructions *string
		input        []schemas.ResponsesMessage
		want         []string
	}{
		{"instructions and developer input both reach system, instructions first", schemas.Ptr("BASE_MUST_SURVIVE"), []schemas.ResponsesMessage{developer, user}, []string{"BASE_MUST_SURVIVE", "DEVELOPER_MUST_SURVIVE"}},
		{"instructions alone", schemas.Ptr("BASE_MUST_SURVIVE"), []schemas.ResponsesMessage{user}, []string{"BASE_MUST_SURVIVE"}},
		{"developer input alone", nil, []schemas.ResponsesMessage{developer, user}, []string{"DEVELOPER_MUST_SURVIVE"}},
		{"empty instructions add nothing", schemas.Ptr(""), []schemas.ResponsesMessage{developer, user}, []string{"DEVELOPER_MUST_SURVIVE"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ToGeminiResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.5-flash",
				Input:    tc.input,
				Params:   &schemas.ResponsesParameters{Instructions: tc.instructions},
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if out.SystemInstruction == nil {
				t.Fatalf("systemInstruction missing, want %q", tc.want)
			}
			var got []string
			for _, part := range out.SystemInstruction.Parts {
				got = append(got, part.Text)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("systemInstruction parts = %q, want %q", got, tc.want)
			}
			if len(out.Contents) != 1 || out.Contents[0].Role != "user" {
				t.Fatalf("expected only the user turn in contents, got %+v", out.Contents)
			}
		})
	}
}

// /genai clients send Vertex's string session_id or the Gemini API's int64 one. Either form rides
// as prompt_cache_key, so only a Vertex key with session routing puts it back on the wire.
func TestGenAISessionIDRidesAsPromptCacheKey(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	const contents = `"model":"vertex/gemini-3.8-flash","contents":[{"role":"user","parts":[{"text":"hi"}]}]`
	for _, tc := range []struct {
		name, field, want string
	}{
		{"string", `"session_id":"prefix-1"`, "prefix-1"},
		{"camelCase is not read", `"sessionId":"prefix-2"`, ""},
		{"Gemini API number", `"session_id":12345`, "12345"},
		{"null", `"session_id":null`, ""},
		{"empty", `"session_id":""`, ""},
		{"absent", `"labels":{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var in GeminiGenerationRequest
			if err := sonic.Unmarshal([]byte("{"+contents+","+tc.field+"}"), &in); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			got := ""
			if key := in.ToBifrostResponsesRequest(ctx).Params.PromptCacheKey; key != nil {
				got = *key
			}
			if got != tc.want {
				t.Fatalf("prompt_cache_key = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("a non-string, non-number value is rejected", func(t *testing.T) {
		var in GeminiGenerationRequest
		if err := sonic.Unmarshal([]byte(`{"session_id":true}`), &in); err == nil {
			t.Fatal("want an error for a boolean session_id")
		}
	})

	t.Run("marshals in the form it was received", func(t *testing.T) {
		for body, want := range map[string]string{
			`{"session_id":12345}`: `"session_id":12345`,
			`{"session_id":"abc"}`: `"session_id":"abc"`,
		} {
			var in GeminiGenerationRequest
			if err := sonic.Unmarshal([]byte(body), &in); err != nil {
				t.Fatalf("unmarshal %s: %v", body, err)
			}
			out, err := providerUtils.MarshalSorted(&in)
			if err != nil || !strings.Contains(string(out), want) {
				t.Fatalf("marshal %s = %s, %v; want it to contain %s", body, out, err, want)
			}
		}
	})

	// The Gemini API's session_id is an int64, so a string prompt_cache_key must never reach it.
	t.Run("Gemini API requests never carry it", func(t *testing.T) {
		chat, err := ToGeminiChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-3.8-flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
			Params:   &schemas.ChatParameters{PromptCacheKey: new("prefix-1")},
		})
		if err != nil {
			t.Fatalf("chat: %v", err)
		}
		responses, err := ToGeminiResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-3.8-flash",
			Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
			Params:   &schemas.ResponsesParameters{PromptCacheKey: new("prefix-1")},
		})
		if err != nil {
			t.Fatalf("responses: %v", err)
		}
		for name, req := range map[string]*GeminiGenerationRequest{"chat": chat, "responses": responses} {
			body, err := providerUtils.MarshalSorted(req)
			if err != nil || strings.Contains(string(body), "ession") {
				t.Fatalf("%s body = %s, %v; want no session id", name, body, err)
			}
		}
	})
}

// Regression tests for issue #8546: Gemini/Vertex received the full "<id>_ts_<sig>" string
// as functionCall.id / functionResponse.id.
//
// Bifrost embeds a thought signature into the tool-call id on the way out to the client,
// because the Anthropic and OpenAI wire formats have no per-tool-call signature field. On
// the way back to Gemini the signature is lifted into Part.ThoughtSignature, but the joined
// id was forwarded unchanged, so Gemini saw a ~500-character id with the base64 signature
// in it as plain text -- and a model asked to reference a call by its id reproduced the
// whole string. The id Gemini issued is the base id, so that is what must go back.
//
// The same stripping is already applied for OpenAI; see the utils.StripThoughtSignature
// call sites in core/providers/openai.

// thoughtSignatureCallID builds the client-facing id Bifrost hands out for a call that
// carried a thought signature, and returns it alongside the raw signature bytes.
func thoughtSignatureCallID(t *testing.T, baseID string, raw []byte) (string, []byte) {
	t.Helper()
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	return baseID + thoughtSignatureSeparator + encoded, raw
}

// TestResponsesStripsThoughtSignatureFromGeminiIDs covers the /anthropic/v1/messages ->
// Gemini path named in the issue: the id on the wire is the base id, while the signature
// still reaches Gemini through thoughtSignature.
func TestResponsesStripsThoughtSignatureFromGeminiIDs(t *testing.T) {
	callID, raw := thoughtSignatureCallID(t, "call_1", []byte{0x01, 0x02, 0x03})

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	out, err := ToGeminiResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-3-pro-preview",
		Input: []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("What is the weather in Tokyo?")},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr(callID),
					Name:      schemas.Ptr("get_weather"),
					Arguments: schemas.Ptr(`{"location":"Tokyo"}`),
				},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(callID),
					Name:   schemas.Ptr("get_weather"),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesToolCallOutputStr: schemas.Ptr(`{"temperature":22}`),
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, out)

	call := findGeminiFunctionCallPart(t, out, "get_weather")
	assert.Equal(t, "call_1", call.FunctionCall.ID,
		"Gemini must receive the id it issued, not the signature-joined one")
	assert.Equal(t, raw, []byte(call.ThoughtSignature),
		"the signature must still reach Gemini through thoughtSignature")

	response := findGeminiFunctionResponsePart(t, out)
	assert.Equal(t, "call_1", response.FunctionResponse.ID,
		"the response id must be stripped the same way so it still pairs with the call")

	// Asserted on the serialized payload, not only the structs: the id was the one field
	// the signature ever travelled through, so any id that still carries it puts the
	// separator back on the wire.
	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), thoughtSignatureSeparator,
		"no id on the wire may carry the thought-signature separator")
}

// TestChatCompletionsStripsThoughtSignatureFromGeminiIDs covers the chat-completions path.
// chat.go embeds the signature into the id it returns to the client there too, so a client
// echoing that id back reaches the same defect in the request converter.
func TestChatCompletionsStripsThoughtSignatureFromGeminiIDs(t *testing.T) {
	callID, raw := thoughtSignatureCallID(t, "call_1", []byte{0x0a, 0x0b, 0x0c})

	out, err := ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
		Model: "gemini-3-pro-preview",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What is the weather in Tokyo?")},
			},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:   schemas.Ptr(callID),
						Type: schemas.Ptr("function"),
						Function: schemas.ChatAssistantMessageToolCallFunction{
							Name:      schemas.Ptr("get_weather"),
							Arguments: `{"location":"Tokyo"}`,
						},
					}},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr(callID)},
				Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"temperature":"22C"}`)},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, out)

	call := findGeminiFunctionCallPart(t, out, "get_weather")
	assert.Equal(t, "call_1", call.FunctionCall.ID)
	assert.Equal(t, raw, []byte(call.ThoughtSignature))

	response := findGeminiFunctionResponsePart(t, out)
	assert.Equal(t, "call_1", response.FunctionResponse.ID)
	// The call-id-to-name map is keyed on the full id the client sent, so stripping the
	// wire id must not cost the response its tool name.
	assert.Equal(t, "get_weather", response.FunctionResponse.Name)

	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), thoughtSignatureSeparator)
}

// TestResponsesPairsStrippedFunctionResponsesWithTheirCalls guards the invariant that makes
// the strip safe. Vertex drops functionCall.id / functionResponse.id and pairs results with
// calls by position, so convertResponsesMessagesToGeminiContents reorders each batch of
// responses to follow the calls using those ids. Stripping only one of the two sides would
// leave every id unmatched and silently fall back to input order.
func TestResponsesPairsStrippedFunctionResponsesWithTheirCalls(t *testing.T) {
	firstID, _ := thoughtSignatureCallID(t, "call_1", []byte{0x01})
	secondID, _ := thoughtSignatureCallID(t, "call_2", []byte{0x02})

	functionCall := func(callID, name, args string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr(callID),
				Name:      schemas.Ptr(name),
				Arguments: schemas.Ptr(args),
			},
		}
	}
	functionOutput := func(callID, name, output string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr(callID),
				Name:   schemas.Ptr(name),
				Output: &schemas.ResponsesToolMessageOutputStruct{
					ResponsesToolCallOutputStr: schemas.Ptr(output),
				},
			},
		}
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	out, err := ToGeminiResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-3-pro-preview",
		Input: []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Weather and time in Tokyo?")},
			},
			functionCall(firstID, "get_weather", `{"location":"Tokyo"}`),
			functionCall(secondID, "get_time", `{"timezone":"Asia/Tokyo"}`),
			// Supplied in the opposite order to the calls, so input order alone cannot
			// produce the expected result.
			functionOutput(secondID, "get_time", `{"time":"09:00"}`),
			functionOutput(firstID, "get_weather", `{"temperature":22}`),
		},
	})
	require.NoError(t, err)
	require.NotNil(t, out)

	var responseIDs []string
	for _, content := range out.Contents {
		for _, part := range content.Parts {
			if part != nil && part.FunctionResponse != nil {
				responseIDs = append(responseIDs, part.FunctionResponse.ID)
			}
		}
	}
	assert.Equal(t, []string{"call_1", "call_2"}, responseIDs,
		"responses must be reordered to follow their calls, matched on the stripped ids")
}

// The /genai egress is the reverse of #8546: a client on the native Gemini wire has a
// thoughtSignature field, so the "<id>_ts_<sig>" form must not reach it. Gemini CLI names
// files after functionCall.id and failed with ENAMETOOLONG on the 500+ char joined id.

// genaiSignedCallsResponse is what Bifrost holds after a Gemini turn with two parallel
// calls, only the first of which Gemini signed.
func genaiSignedCallsResponse(t *testing.T) (*schemas.BifrostResponsesResponse, []byte) {
	t.Helper()
	signedID, raw := thoughtSignatureCallID(t, "call_1", bytes.Repeat([]byte{0x5a}, 400))
	return &schemas.BifrostResponsesResponse{
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(signedID), Name: schemas.Ptr("read_file"), Arguments: schemas.Ptr(`{"path":"a.ts"}`),
				},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_2"), Name: schemas.Ptr("read_file"), Arguments: schemas.Ptr(`{"path":"b.ts"}`),
				},
			},
		},
	}, raw
}

func genaiFunctionCallParts(resp *GenerateContentResponse) []*Part {
	var parts []*Part
	for _, cand := range resp.Candidates {
		if cand.Content == nil {
			continue
		}
		for _, part := range cand.Content.Parts {
			if part.FunctionCall != nil {
				parts = append(parts, part)
			}
		}
	}
	return parts
}

func TestGenAIEgressStripsThoughtSignatureFromIDs(t *testing.T) {
	t.Run("non-streaming", func(t *testing.T) {
		resp, raw := genaiSignedCallsResponse(t)
		out := ToGeminiResponsesResponse(resp)
		calls := genaiFunctionCallParts(out)
		require.Len(t, calls, 2)
		assert.Equal(t, "call_1", calls[0].FunctionCall.ID, "the client gets the id Gemini issued")
		assert.Equal(t, raw, []byte(calls[0].ThoughtSignature), "the signature still rides in thoughtSignature")
		assert.Equal(t, "call_2", calls[1].FunctionCall.ID)
		assert.Empty(t, calls[1].ThoughtSignature)
		body, err := json.Marshal(out)
		require.NoError(t, err)
		assert.NotContains(t, string(body), thoughtSignatureSeparator)
	})

	t.Run("a function_call_output in the output pairs with its stripped call", func(t *testing.T) {
		resp, _ := genaiSignedCallsResponse(t)
		resp.Output = append(resp.Output, schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: resp.Output[0].ResponsesToolMessage.CallID,
				Name:   schemas.Ptr("read_file"),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr(`{"content":"x"}`)},
			},
		})
		out := ToGeminiResponsesResponse(resp)
		var responseIDs []string
		for _, cand := range out.Candidates {
			for _, part := range cand.Content.Parts {
				if part.FunctionResponse != nil {
					responseIDs = append(responseIDs, part.FunctionResponse.ID)
				}
			}
		}
		assert.Equal(t, []string{"call_1"}, responseIDs)
		body, err := json.Marshal(out)
		require.NoError(t, err)
		assert.NotContains(t, string(body), thoughtSignatureSeparator)
	})

	t.Run("streaming, whole calls", func(t *testing.T) {
		resp, raw := genaiSignedCallsResponse(t)
		state := NewBifrostToGeminiStreamState()
		var calls []*Part
		for i := range resp.Output {
			ev := &schemas.BifrostResponsesStreamResponse{
				Type:        schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone,
				OutputIndex: schemas.Ptr(i),
				Item:        &resp.Output[i],
			}
			if chunk := ToGeminiResponsesStreamResponse(ev, state); chunk != nil {
				calls = append(calls, genaiFunctionCallParts(chunk)...)
				body, err := json.Marshal(chunk)
				require.NoError(t, err)
				assert.NotContains(t, string(body), thoughtSignatureSeparator)
			}
		}
		require.Len(t, calls, 2)
		assert.Equal(t, "call_1", calls[0].FunctionCall.ID)
		assert.Equal(t, raw, []byte(calls[0].ThoughtSignature))
		assert.Equal(t, "call_2", calls[1].FunctionCall.ID)
	})
}

// Vertex (and Databricks) omit functionCall.id, so Bifrost names the call after its function.
// Two parallel calls to one function were distinct only through the signature suffix on the
// first; with /genai stripping it, both went out as the same id and both results paired with
// the first call on replay.
const geminiIDLessParallelCallsSSE = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.ts"}},"thoughtSignature":"c2lnbmF0dXJl"},{"functionCall":{"name":"read_file","args":{"path":"b.ts"}}}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.7-flash"}`

// Upstream Gemini IDs come in many shapes: missing (Vertex), plain, holding or ending in "_ts", or
// equal to a function name. Every path that turns them into Bifrost calls must give each call a
// distinct ID that splits back cleanly: /genai egress keeps plain IDs unchanged, returns each
// signature in thoughtSignature, and pairs replayed results with their own calls.
type upstreamGenCall struct {
	id, name string
	sig      []byte
}

var upstreamGenIDs = []string{"", "x", "x_2", "f", "x_ts", "x_ts_a", "x_ts_b"}
var upstreamGenNames = []string{"f", "f_ts", "f_ts_g"}

// forEachUpstreamCallSet calls fn with every two-call set and a seeded sample of three-call sets,
// skipping sets where upstream itself repeats an ID.
func forEachUpstreamCallSet(fn func(label string, calls []upstreamGenCall)) {
	gen := func(c, id, name int, signed bool) upstreamGenCall {
		call := upstreamGenCall{id: upstreamGenIDs[id], name: upstreamGenNames[name]}
		if signed {
			call.sig = []byte(fmt.Sprintf("sig%d", c))
		}
		return call
	}
	emit := func(calls []upstreamGenCall) {
		seen := map[string]bool{}
		for _, c := range calls {
			if c.id != "" && seen[c.id] {
				return
			}
			seen[c.id] = true
		}
		fn(fmt.Sprintf("%+v", calls), calls)
	}
	per := len(upstreamGenIDs) * len(upstreamGenNames) * 2
	for a := 0; a < per; a++ {
		for b := 0; b < per; b++ {
			emit([]upstreamGenCall{gen(0, a/6, a/2%3, a%2 == 0), gen(1, b/6, b/2%3, b%2 == 0)})
		}
	}
	rng := rand.New(rand.NewPCG(3, 4))
	for i := 0; i < 1500; i++ {
		calls := make([]upstreamGenCall, 3)
		for c := range calls {
			calls[c] = gen(c, rng.IntN(len(upstreamGenIDs)), rng.IntN(len(upstreamGenNames)), rng.IntN(2) == 0)
		}
		emit(calls)
	}
}

// streamCanForeseeUpstreamIDs reports whether a stream path can avoid every collision in calls: it
// cannot when an explicit ID arrives after an earlier call already took that ID as its fallback.
func streamCanForeseeUpstreamIDs(calls []upstreamGenCall) bool {
	for j, earlier := range calls {
		src := earlier.id
		if src == "" {
			src = earlier.name
		} else if !hasSignatureSeparator(src) {
			continue
		}
		for _, later := range calls[j+1:] {
			if later.id != "" && (later.id == noSignatureSeparator(src) || strings.HasPrefix(later.id, noSignatureSeparator(src)+"_")) {
				return false
			}
		}
	}
	return true
}

func TestGenAIEgressKeepsEveryUpstreamCallIDShapeDistinct(t *testing.T) {
	check := func(t *testing.T, label string, calls []upstreamGenCall, egress []*Part) {
		require.Len(t, egress, len(calls), label)
		var userParts []*Part
		for k, p := range egress {
			id := p.FunctionCall.ID
			require.NotEmpty(t, id, label)
			for _, q := range egress[:k] {
				require.NotEqual(t, q.FunctionCall.ID, id, "%s: egress ids collide", label)
			}
			if c := calls[k]; c.id != "" && !hasSignatureSeparator(c.id) {
				require.Equal(t, c.id, id, "%s: a plain upstream id must reach the client unchanged", label)
			}
			if len(calls[k].sig) > 0 {
				require.Equal(t, calls[k].sig, []byte(p.ThoughtSignature), "%s: call %d lost its signature", label, k)
			}
			userParts = append(userParts, &Part{FunctionResponse: &FunctionResponse{ID: id, Name: p.FunctionCall.Name,
				Response: json.RawMessage(fmt.Sprintf(`{"output":"%d"}`, k))}})
		}
		// Replay: each result pairs with its own call.
		model := make([]*Part, len(egress))
		for k, p := range egress {
			fc := *p.FunctionCall
			fc.Args = json.RawMessage(`{}`)
			fc.WillContinue = nil
			model[k] = &Part{FunctionCall: &fc, ThoughtSignature: p.ThoughtSignature}
		}
		msgs := convertGeminiContentsToResponsesMessages([]Content{{Role: "model", Parts: model}, {Role: "user", Parts: userParts}})
		var internal []string
		for _, m := range msgs {
			switch *m.Type {
			case schemas.ResponsesMessageTypeFunctionCall:
				internal = append(internal, *m.ResponsesToolMessage.CallID)
			case schemas.ResponsesMessageTypeFunctionCallOutput:
				var k int
				fmt.Sscan(*m.ResponsesToolMessage.Output.ResponsesToolCallOutputStr, &k)
				require.Equal(t, internal[k], *m.ResponsesToolMessage.CallID, "%s: replayed result %d paired with another call", label, k)
			}
		}
	}
	parts := func(calls []upstreamGenCall) []*Part {
		var out []*Part
		for k, c := range calls {
			out = append(out, &Part{FunctionCall: &FunctionCall{ID: c.id, Name: c.name, Args: json.RawMessage(fmt.Sprintf(`{"k":%d}`, k))}, ThoughtSignature: c.sig})
		}
		return out
	}
	streamedArgsSSE := func(calls []upstreamGenCall) string {
		var b strings.Builder
		line := func(part map[string]any) {
			chunk, _ := json.Marshal(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{part}}}}, "modelVersion": "gemini-3.7-flash"})
			b.WriteString("data: " + string(chunk) + "\n")
		}
		for k, c := range calls {
			fc := map[string]any{"name": c.name, "willContinue": true}
			if c.id != "" {
				fc["id"] = c.id
			}
			start := map[string]any{"functionCall": fc}
			if len(c.sig) > 0 {
				start["thoughtSignature"] = base64.StdEncoding.EncodeToString(c.sig)
			}
			line(start)
			line(map[string]any{"functionCall": map[string]any{"partialArgs": []any{map[string]any{"jsonPath": "$.k", "numberValue": k}}, "willContinue": true}})
			line(map[string]any{"functionCall": map[string]any{}})
		}
		b.WriteString(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.7-flash"}` + "\n")
		return b.String()
	}
	streamCalls := func(chunks []*GenerateContentResponse) []*Part {
		var out []*Part
		for _, chunk := range chunks {
			for _, cand := range chunk.Candidates {
				if cand.Content == nil {
					continue
				}
				for _, p := range cand.Content.Parts {
					if p.FunctionCall != nil && p.FunctionCall.Name != "" {
						out = append(out, p)
					}
				}
			}
		}
		return out
	}

	n := 0
	forEachUpstreamCallSet(func(label string, calls []upstreamGenCall) {
		n++
		resp := &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: parts(calls)}, FinishReason: "STOP"}}}
		check(t, "non-streaming "+label, calls, genaiFunctionCallParts(ToGeminiResponsesResponse(resp.ToResponsesBifrostResponsesResponse())))
		if !streamCanForeseeUpstreamIDs(calls) {
			return
		}
		state := acquireGeminiResponsesStreamState()
		events, bifrostErr := resp.ToBifrostResponsesStream(0, state)
		releaseGeminiResponsesStreamState(state)
		require.Nil(t, bifrostErr)
		check(t, "streaming "+label, calls, streamCalls(geminiGenAIChunks(events, false)))

		args := replayGeminiResponsesStream(t, streamedArgsSSE(calls), "")
		check(t, "streamed args, whole-call egress "+label, calls, streamCalls(geminiGenAIChunks(args, false)))
		check(t, "streamed args, partialArgs egress "+label, calls, streamCalls(geminiGenAIChunks(args, true)))
	})
	t.Logf("checked %d upstream call sets", n)
}

// Chat completions carries the signature only in the tool call ID, so every upstream ID shape must
// become an ID that is unique in its response and splits back into the original base and signature.
func TestChatToolCallIDsSplitCleanlyForEveryUpstreamIDShape(t *testing.T) {
	check := func(t *testing.T, label string, calls []upstreamGenCall, ids []string) {
		require.Len(t, ids, len(calls), label)
		bases := map[string]bool{}
		for k, id := range ids {
			base, encoded, joined := strings.Cut(id, thoughtSignatureSeparator)
			require.False(t, bases[base], "%s: tool call ids share base %q: %v", label, base, ids)
			bases[base] = true
			if c := calls[k]; c.id != "" && !hasSignatureSeparator(c.id) {
				require.Equal(t, c.id, base, "%s: a plain upstream id must survive", label)
			}
			if len(calls[k].sig) == 0 {
				require.False(t, joined, "%s: unsigned call %d id %q holds the separator", label, k, id)
				continue
			}
			require.True(t, joined, label)
			sig, err := base64.RawURLEncoding.DecodeString(encoded)
			require.NoError(t, err, label)
			require.Equal(t, calls[k].sig, sig, "%s: call %d signature did not split back out", label, k)
		}
	}
	forEachUpstreamCallSet(func(label string, calls []upstreamGenCall) {
		var parts []*Part
		for k, c := range calls {
			parts = append(parts, &Part{FunctionCall: &FunctionCall{ID: c.id, Name: c.name, Args: json.RawMessage(fmt.Sprintf(`{"k":%d}`, k))}, ThoughtSignature: c.sig})
		}
		resp := &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: parts}, FinishReason: "STOP"}}}

		var ids []string
		for _, tc := range resp.ToBifrostChatResponse().Choices[0].Message.ToolCalls {
			ids = append(ids, *tc.ID)
		}
		check(t, "non-streaming "+label, calls, ids)

		if !streamCanForeseeUpstreamIDs(calls) {
			return
		}
		ids = ids[:0]
		chunks, bifrostErr, _ := resp.ToBifrostChatCompletionStream(NewGeminiStreamState())
		require.Nil(t, bifrostErr)
		for _, chunk := range chunks {
			for _, choice := range chunk.Choices {
				if choice.Delta == nil {
					continue
				}
				for _, tc := range choice.Delta.ToolCalls {
					if tc.ID != nil {
						ids = append(ids, *tc.ID)
					}
				}
			}
		}
		check(t, "streaming "+label, calls, ids)
	})
}

func TestGenAIIDLessUpstreamCallsKeepDistinctIDs(t *testing.T) {
	chunks := geminiSSEChunks(t, geminiIDLessParallelCallsSSE)
	require.Len(t, chunks, 1)

	t.Run("non-streaming, replayed to a provider that pairs by id", func(t *testing.T) {
		calls := genaiFunctionCallParts(ToGeminiResponsesResponse(chunks[0].ToResponsesBifrostResponsesResponse()))
		require.Len(t, calls, 2)
		assert.NotEqual(t, calls[0].FunctionCall.ID, calls[1].FunctionCall.ID)
		assert.NotContains(t, calls[0].FunctionCall.ID+calls[1].FunctionCall.ID, thoughtSignatureSeparator)
		assert.Equal(t, []byte("signature"), []byte(calls[0].ThoughtSignature))

		// Gemini CLI echoes the calls and answers each by its id.
		var userParts []*Part
		for _, call := range calls {
			userParts = append(userParts, &Part{FunctionResponse: &FunctionResponse{
				ID: call.FunctionCall.ID, Name: call.FunctionCall.Name, Response: json.RawMessage(`{"content":"x"}`),
			}})
		}
		turn2 := &GeminiGenerationRequest{Model: "anthropic/claude-haiku-4-5", Contents: []Content{
			{Role: "user", Parts: []*Part{{Text: "read both"}}},
			{Role: "model", Parts: calls},
			{Role: "user", Parts: userParts},
		}}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		toAnthropic, err := anthropic.ToAnthropicResponsesRequest(ctx, turn2.ToBifrostResponsesRequest(ctx))
		require.NoError(t, err)
		body, err := json.Marshal(toAnthropic.Messages)
		require.NoError(t, err)
		var useIDs, resultIDs []string
		for _, block := range gjson.GetBytes(body, "#.content|@flatten").Array() {
			switch block.Get("type").String() {
			case "tool_use":
				useIDs = append(useIDs, block.Get("id").String())
			case "tool_result":
				resultIDs = append(resultIDs, block.Get("tool_use_id").String())
			}
		}
		require.Len(t, useIDs, 2)
		assert.NotEqual(t, useIDs[0], useIDs[1])
		assert.Equal(t, useIDs, resultIDs, "each tool_result answers its own tool_use")
	})

	t.Run("fallback ids skip explicit ids in the same candidate", func(t *testing.T) {
		parts := []*Part{
			{FunctionCall: &FunctionCall{ID: "read_file_2", Name: "read_file", Args: json.RawMessage(`{"path":"a.ts"}`)}},
			{FunctionCall: &FunctionCall{Name: "read_file", Args: json.RawMessage(`{"path":"b.ts"}`)}, ThoughtSignature: []byte("signature")},
			{FunctionCall: &FunctionCall{Name: "read_file", Args: json.RawMessage(`{"path":"c.ts"}`)}},
		}
		out := convertGeminiCandidatesToResponsesOutput([]*Candidate{{Content: &Content{Role: "model", Parts: parts}}}, "msg_1")
		seen := map[string]bool{}
		for _, m := range out {
			if m.ResponsesToolMessage == nil || m.ResponsesToolMessage.CallID == nil {
				continue
			}
			id := providerUtils.StripThoughtSignature(*m.ResponsesToolMessage.CallID)
			assert.False(t, seen[id], "duplicate call id %q", id)
			seen[id] = true
		}
		assert.Len(t, seen, 3)
	})

	t.Run("function names containing the signature separator keep distinct ids", func(t *testing.T) {
		call := func(name, path string, sig []byte) *Part {
			return &Part{FunctionCall: &FunctionCall{Name: name, Args: json.RawMessage(`{"path":"` + path + `"}`)}, ThoughtSignature: sig}
		}
		parts := []*Part{
			call("get_ts", "a", []byte("signature")), call("get_ts", "b", nil), call("get_ts", "c", nil),
			call("get_ts_weather", "d", nil), call("get_ts_weather", "e", nil),
		}
		resp := &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: parts}, FinishReason: "STOP"}}}
		calls := genaiFunctionCallParts(ToGeminiResponsesResponse(resp.ToResponsesBifrostResponsesResponse()))
		require.Len(t, calls, 5)
		seen := map[string]bool{}
		var answers []*Part
		for _, c := range calls {
			assert.False(t, seen[c.FunctionCall.ID], "duplicate egress id %q", c.FunctionCall.ID)
			assert.True(t, strings.HasPrefix(c.FunctionCall.ID, "get_ts"), "egress id %q was cut at the signature separator", c.FunctionCall.ID)
			seen[c.FunctionCall.ID] = true
			answers = append(answers, &Part{FunctionResponse: &FunctionResponse{ID: c.FunctionCall.ID, Name: c.FunctionCall.Name,
				Response: json.RawMessage(`{"output":"` + gjson.GetBytes(c.FunctionCall.Args, "path").String() + `"}`)}})
		}
		// Replay: each output pairs with the call whose arguments it echoes.
		msgs := convertGeminiContentsToResponsesMessages([]Content{{Role: "model", Parts: calls}, {Role: "user", Parts: answers}})
		args := map[string]string{}
		var outputs int
		for _, m := range msgs {
			switch *m.Type {
			case schemas.ResponsesMessageTypeFunctionCall:
				args[*m.ResponsesToolMessage.CallID] = *m.ResponsesToolMessage.Arguments
			case schemas.ResponsesMessageTypeFunctionCallOutput:
				outputs++
				out := *m.ResponsesToolMessage.Output.ResponsesToolCallOutputStr
				assert.Equal(t, gjson.Get(args[*m.ResponsesToolMessage.CallID], "path").String(), out, "output paired with the wrong call")
			}
		}
		assert.Equal(t, 5, outputs)
	})

	t.Run("streaming, whole calls", func(t *testing.T) {
		state := acquireGeminiResponsesStreamState()
		defer releaseGeminiResponsesStreamState(state)
		events, bifrostErr := chunks[0].ToBifrostResponsesStream(0, state)
		require.Nil(t, bifrostErr)
		egress := NewBifrostToGeminiStreamState()
		var ids []string
		for _, ev := range events {
			if out := ToGeminiResponsesStreamResponse(ev, egress); out != nil {
				for _, call := range genaiFunctionCallParts(out) {
					ids = append(ids, call.FunctionCall.ID)
				}
			}
		}
		require.Len(t, ids, 2)
		assert.NotEqual(t, ids[0], ids[1])
		assert.NotContains(t, ids[0]+ids[1], thoughtSignatureSeparator)
	})
}

// TestGenAIStrippedIDsRoundTrip sends the stripped ids back the way Gemini CLI does
// (functionCall with id + thoughtSignature, then functionResponse with the same id) and
// checks the next turn still pairs every result with its call, on Gemini and on a provider
// that pairs by exact id. The no-id variant covers clients that drop ids: two same-name
// calls, only the first signed.
func TestGenAIStrippedIDsRoundTrip(t *testing.T) {
	for _, keepIDs := range []bool{true, false} {
		t.Run(fmt.Sprintf("ids=%v", keepIDs), func(t *testing.T) {
			resp, raw := genaiSignedCallsResponse(t)
			calls := genaiFunctionCallParts(ToGeminiResponsesResponse(resp))
			require.Len(t, calls, 2)

			var modelParts, userParts []*Part
			for _, call := range calls {
				echoed := *call
				fc := *call.FunctionCall
				if !keepIDs {
					fc.ID = ""
				}
				echoed.FunctionCall = &fc
				modelParts = append(modelParts, &echoed)
				userParts = append(userParts, &Part{FunctionResponse: &FunctionResponse{
					ID: fc.ID, Name: fc.Name, Response: json.RawMessage(`{"content":"x"}`),
				}})
			}
			turn2 := &GeminiGenerationRequest{Contents: []Content{
				{Role: "user", Parts: []*Part{{Text: "read both"}}},
				{Role: "model", Parts: modelParts},
				{Role: "user", Parts: userParts},
			}}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			turn2.Model = "gemini/gemini-3-pro-preview"
			bifrostReq := turn2.ToBifrostResponsesRequest(ctx)
			require.NotNil(t, bifrostReq)

			// Inside Bifrost the signed call is "<id>_ts_<sig>" again, on the call and on its output,
			// which is what egress that reads the signature only from the ID (Databricks) needs.
			var callIDs, outputIDs []string
			for _, msg := range bifrostReq.Input {
				switch {
				case msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeFunctionCall:
					callIDs = append(callIDs, *msg.ResponsesToolMessage.CallID)
				case msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeFunctionCallOutput:
					outputIDs = append(outputIDs, *msg.ResponsesToolMessage.CallID)
				}
			}
			require.Len(t, callIDs, 2)
			assert.Equal(t, callIDs, outputIDs)
			assert.Equal(t, base64.RawURLEncoding.EncodeToString(raw), strings.SplitN(callIDs[0], thoughtSignatureSeparator, 2)[1])
			assert.NotContains(t, callIDs[1], thoughtSignatureSeparator)

			toGemini, err := ToGeminiResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			var gotCalls, gotResponses []*Part
			for _, content := range toGemini.Contents {
				for _, part := range content.Parts {
					if part.FunctionCall != nil {
						gotCalls = append(gotCalls, part)
					}
					if part.FunctionResponse != nil {
						gotResponses = append(gotResponses, part)
					}
				}
			}
			require.Len(t, gotCalls, 2)
			require.Len(t, gotResponses, 2)
			assert.Equal(t, raw, []byte(gotCalls[0].ThoughtSignature), "the first call keeps its signature")
			assert.NotEqual(t, raw, []byte(gotCalls[1].ThoughtSignature), "the first call's signature stays on the first call")
			for i := range gotCalls {
				assert.Equal(t, gotCalls[i].FunctionCall.ID, gotResponses[i].FunctionResponse.ID, "result %d pairs with its call", i)
			}
			if keepIDs {
				assert.Equal(t, "call_1", gotCalls[0].FunctionCall.ID)
				assert.Equal(t, "call_2", gotCalls[1].FunctionCall.ID)
			}

			bifrostReq.Provider, bifrostReq.Model = schemas.Anthropic, "claude-haiku-4-5"
			toAnthropic, err := anthropic.ToAnthropicResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			body, err := json.Marshal(toAnthropic.Messages)
			require.NoError(t, err)
			var useIDs, resultIDs []string
			for _, block := range gjson.GetBytes(body, "#.content|@flatten").Array() {
				switch block.Get("type").String() {
				case "tool_use":
					useIDs = append(useIDs, block.Get("id").String())
				case "tool_result":
					resultIDs = append(resultIDs, block.Get("tool_use_id").String())
				}
			}
			require.Len(t, useIDs, 2)
			assert.Equal(t, useIDs, resultIDs, "every tool_result answers the tool_use before it")
		})
	}
}

// TestVertexEntryPointStripsThoughtSignatureFromGeminiIDs covers the other host that reaches
// these converters. Vertex has no converters of its own: core/providers/vertex/vertex.go
// calls ToGeminiChatCompletionRequestWithImageURLSchemes and
// ToGeminiResponsesRequestWithImageURLSchemes, which delegate to the two functions fixed
// here. This drives the chat entry point Vertex uses so that delegation stays asserted
// rather than assumed.
func TestVertexEntryPointStripsThoughtSignatureFromGeminiIDs(t *testing.T) {
	callID, raw := thoughtSignatureCallID(t, "call_1", []byte{0x0d, 0x0e})

	out, err := ToGeminiChatCompletionRequestWithImageURLSchemes(nil, &schemas.BifrostChatRequest{
		Model: "gemini-3-pro-preview",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:   schemas.Ptr(callID),
						Type: schemas.Ptr("function"),
						Function: schemas.ChatAssistantMessageToolCallFunction{
							Name:      schemas.Ptr("get_weather"),
							Arguments: `{"location":"Tokyo"}`,
						},
					}},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr(callID)},
				Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"temperature":"22C"}`)},
			},
		},
	}, "http", "https", "gs")
	require.NoError(t, err)
	require.NotNil(t, out)

	call := findGeminiFunctionCallPart(t, out, "get_weather")
	assert.Equal(t, "call_1", call.FunctionCall.ID)
	assert.Equal(t, raw, []byte(call.ThoughtSignature))
	assert.Equal(t, "call_1", findGeminiFunctionResponsePart(t, out).FunctionResponse.ID)
}

func findGeminiFunctionCallPart(t *testing.T, req *GeminiGenerationRequest, name string) *Part {
	t.Helper()
	for _, content := range req.Contents {
		for _, part := range content.Parts {
			if part != nil && part.FunctionCall != nil && part.FunctionCall.Name == name {
				return part
			}
		}
	}
	require.FailNowf(t, "function call not found", "no functionCall part named %q", name)
	return nil
}

func findGeminiFunctionResponsePart(t *testing.T, req *GeminiGenerationRequest) *Part {
	t.Helper()
	for _, content := range req.Contents {
		for _, part := range content.Parts {
			if part != nil && part.FunctionResponse != nil {
				return part
			}
		}
	}
	require.FailNow(t, "no functionResponse part found")
	return nil
}

// BenchmarkResponsesSignatureBearingCallIDs measures the request-path cost of the strip on
// the shape that pays for it: a history of signature-bearing tool calls and their outputs,
// which is the common case once a Gemini 3 conversation has used a tool. The strip is one
// strings.Cut per call and per output, returning a substring of the existing id, so it adds
// no allocation of its own.
func BenchmarkResponsesSignatureBearingCallIDs(b *testing.B) {
	const turns = 8
	sig := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 256))

	input := []schemas.ResponsesMessage{{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Weather in Tokyo?")},
	}}
	for i := 0; i < turns; i++ {
		callID := fmt.Sprintf("call_%d%s%s", i, thoughtSignatureSeparator, sig)
		input = append(input,
			schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr(callID),
					Name:      schemas.Ptr("get_weather"),
					Arguments: schemas.Ptr(`{"location":"Tokyo"}`),
				},
			},
			schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(callID),
					Name:   schemas.Ptr("get_weather"),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesToolCallOutputStr: schemas.Ptr(`{"temperature":22}`),
					},
				},
			},
		)
	}

	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-3-pro-preview",
		Input:    input,
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := ToGeminiResponsesRequest(ctx, req)
		if err != nil || out == nil {
			b.Fatalf("conversion failed: %v", err)
		}
	}
}

// Long decode: a hop that hits the per-call cap ends with finishReason CONTINUATION and a
// continuationToken the client resends. Dropping either makes an SDK's automatic
// continuation read a truncated hop as a finished answer.
func TestGeminiContinuationResponseRoundTrip(t *testing.T) {
	upstream := `{"candidates":[{"content":{"role":"model","parts":[{"text":"hop one"}]},"finishReason":"CONTINUATION","continuationToken":"tok-1"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":65536,"totalTokenCount":65540}}`
	var resp GenerateContentResponse
	if err := sonic.Unmarshal([]byte(upstream), &resp); err != nil {
		t.Fatalf("decode upstream: %v", err)
	}

	bifrostResp := resp.ToResponsesBifrostResponsesResponse()
	if bifrostResp.StopReason == nil {
		t.Error("bifrost stop reason = nil, want continuation")
	} else if *bifrostResp.StopReason != "continuation" {
		t.Errorf("bifrost stop reason = %q, want continuation (Bifrost-format reasons are lowercase)", *bifrostResp.StopReason)
	}

	out, err := sonic.Marshal(ToGeminiResponsesResponse(bifrostResp))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got := gjson.GetBytes(out, "candidates.0.finishReason").String(); got != "CONTINUATION" {
		t.Errorf("finishReason = %q, want CONTINUATION; body %s", got, out)
	}
	if got := gjson.GetBytes(out, "candidates.0.continuationToken").String(); got != "tok-1" {
		t.Errorf("continuationToken = %q, want tok-1; body %s", got, out)
	}
}

func TestGeminiContinuationStreamRoundTrip(t *testing.T) {
	chunks := []*GenerateContentResponse{
		{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{{Text: "hop one"}}}}}},
		{
			Candidates:    []*Candidate{{FinishReason: FinishReasonContinuation, ContinuationToken: "tok-1"}},
			UsageMetadata: &GenerateContentResponseUsageMetadata{PromptTokenCount: 4, CandidatesTokenCount: 65536, TotalTokenCount: 65540},
		},
	}
	forward := &GeminiResponsesStreamState{}
	forward.flush()
	reverse := NewBifrostToGeminiStreamState()

	var finish FinishReason
	var token string
	seq := 0
	for _, chunk := range chunks {
		events, bifrostErr := chunk.ToBifrostResponsesStream(seq, forward)
		if bifrostErr != nil {
			t.Fatalf("forward conversion: %v", bifrostErr)
		}
		seq += len(events)
		for _, event := range events {
			out := ToGeminiResponsesStreamResponse(event, reverse)
			if out == nil {
				continue
			}
			for _, candidate := range out.Candidates {
				if candidate.FinishReason != "" {
					finish = candidate.FinishReason
				}
				if candidate.ContinuationToken != "" {
					token = candidate.ContinuationToken
				}
			}
		}
	}
	if finish != FinishReasonContinuation {
		t.Errorf("finishReason = %q, want CONTINUATION", finish)
	}
	if token != "tok-1" {
		t.Errorf("continuationToken = %q, want tok-1", token)
	}
}

// The next hop resends the original request plus only the latest token, in either spelling.
func TestGeminiContinuationRequestRoundTrip(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for name, body := range map[string]string{
		"camelCase":  `{"model":"gemini/gemini-4-argon","contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":262144},"continuationToken":"tok-1"}`,
		"snake_case": `{"model":"gemini/gemini-4-argon","contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":262144},"continuation_token":"tok-1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			var in GeminiGenerationRequest
			if err := sonic.Unmarshal([]byte(body), &in); err != nil {
				t.Fatalf("decode: %v", err)
			}
			out, err := ToGeminiResponsesRequest(ctx, in.ToBifrostResponsesRequest(ctx))
			if err != nil {
				t.Fatalf("ToGeminiResponsesRequest: %v", err)
			}
			wire, err := providerUtils.MarshalSorted(out)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if got := gjson.GetBytes(wire, "continuationToken").String(); got != "tok-1" {
				t.Errorf("continuationToken = %q, want tok-1; body %s", got, wire)
			}
			if gjson.GetBytes(wire, "continuation_token").Exists() {
				t.Errorf("snake_case continuation_token must not reach the wire; body %s", wire)
			}
		})
	}
}

// TestGeminiResponsesRawAttachment verifies a Gemini chunk's raw payload rides on the event carrying its text or its
// function call's whole arguments, so the closing events a finishing chunk also expands into never hold text they do
// not back, and that the payload is declared only when that one event carries all of the chunk's text and arguments.
func TestGeminiResponsesRawAttachment(t *testing.T) {
	textChunk := func(finish FinishReason, texts ...string) *GenerateContentResponse {
		parts := make([]*Part, 0, len(texts))
		for _, text := range texts {
			parts = append(parts, &Part{Text: text})
		}
		return &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: parts}, FinishReason: finish}}}
	}
	callChunk := func(parts ...*Part) *GenerateContentResponse {
		return &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: parts}}}}
	}
	cases := map[string]struct {
		chunks     []*GenerateContentResponse
		wantType   schemas.ResponsesStreamResponseType
		wantFormat schemas.RawResponseFormat
		notLast    bool // the chunk also expands into closing events after its text
	}{
		"first chunk": {
			chunks:     []*GenerateContentResponse{textChunk("", "Hello")},
			wantType:   schemas.ResponsesStreamResponseTypeOutputTextDelta,
			wantFormat: schemas.RawResponseFormatGeminiStreamChunk,
		},
		"finishing chunk": {
			chunks:     []*GenerateContentResponse{textChunk("", "Hello"), textChunk(FinishReasonStop, " there")},
			wantType:   schemas.ResponsesStreamResponseTypeOutputTextDelta,
			wantFormat: schemas.RawResponseFormatGeminiStreamChunk,
			notLast:    true,
		},
		"finishing chunk without text": {
			chunks:     []*GenerateContentResponse{textChunk("", "Hello"), textChunk(FinishReasonStop)},
			wantType:   schemas.ResponsesStreamResponseTypeCompleted,
			wantFormat: schemas.RawResponseFormatGeminiStreamChunk,
		},
		"text spread over several deltas": {
			chunks:   []*GenerateContentResponse{textChunk("", "Hello"), textChunk(FinishReasonStop, " there", " friend")},
			wantType: schemas.ResponsesStreamResponseTypeCompleted,
		},
		"one function call": {
			chunks:     []*GenerateContentResponse{callChunk(&Part{FunctionCall: &FunctionCall{Name: "notify", Args: json.RawMessage(`{"to":"alex@example.com"}`)}})},
			wantType:   schemas.ResponsesStreamResponseTypeOutputItemDone,
			wantFormat: schemas.RawResponseFormatGeminiStreamChunk,
		},
		"text and a function call": {
			chunks:   []*GenerateContentResponse{callChunk(&Part{Text: "Sending"}, &Part{FunctionCall: &FunctionCall{Name: "notify", Args: json.RawMessage(`{"to":"alex@example.com"}`)}})},
			wantType: schemas.ResponsesStreamResponseTypeOutputItemDone,
		},
		"two function calls": {
			chunks: []*GenerateContentResponse{callChunk(
				&Part{FunctionCall: &FunctionCall{Name: "notify", Args: json.RawMessage(`{"to":"alex@example.com"}`)}},
				&Part{FunctionCall: &FunctionCall{Name: "notify", Args: json.RawMessage(`{"to":"sam@example.com"}`)}},
			)},
			wantType: schemas.ResponsesStreamResponseTypeOutputItemDone,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			state := &GeminiResponsesStreamState{}
			state.flush()
			var responses []*schemas.BifrostResponsesStreamResponse
			for _, chunk := range tc.chunks {
				converted, bifrostErr := chunk.ToBifrostResponsesStream(0, state)
				require.Nil(t, bifrostErr)
				responses = converted
			}

			rawIdx, format := geminiResponsesRawAttachment(responses)

			require.GreaterOrEqual(t, rawIdx, 0)
			assert.Equal(t, tc.wantType, responses[rawIdx].Type)
			assert.Equal(t, tc.wantFormat, format)
			if tc.notLast {
				assert.Less(t, rawIdx, len(responses)-1, "raw must move off the closing events")
			}
		})
	}
}

// The /anthropic ingress routed to gemini-4: Claude Code style thinking.budget_tokens
// must reach Google as thinkingLevel, because gemini-4 rejects thinkingBudget.
// Source: https://ai.google.dev/gemini-api/docs/thinking
func TestAnthropicThinkingBudgetReachesGemini4AsLevel(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &anthropic.AnthropicMessageRequest{
		Model:     "gemini/gemini-4-argon",
		MaxTokens: 16000,
		Messages: []anthropic.AnthropicMessage{
			{Role: anthropic.AnthropicMessageRoleUser, Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("hi")}},
		},
		Thinking: &anthropic.AnthropicThinking{Type: "enabled", BudgetTokens: schemas.Ptr(4096)},
	}
	normalized := req.ToBifrostResponsesRequest(ctx)
	out, err := ToGeminiResponsesRequest(ctx, normalized)
	require.NoError(t, err)
	got := out.GenerationConfig.ThinkingConfig
	require.NotNil(t, got)
	assert.Nil(t, got.ThinkingBudget, "gemini-4 rejects thinkingBudget with a 400")
	require.NotNil(t, got.ThinkingLevel)
	assert.Equal(t, "medium", *got.ThinkingLevel)
}

// stubAudioFetch replaces the audio fetcher for one test. FetchAndEncodeURL refuses the
// loopback addresses httptest listens on by design, so tests stand in for the network here.
// Not safe for t.Parallel.
func stubAudioFetch(t *testing.T, fetch func(ctx context.Context, url string, maxBytes int) (string, string, error)) {
	t.Helper()
	previous := fetchAudioURL
	fetchAudioURL = fetch
	t.Cleanup(func() { fetchAudioURL = previous })
}

// stubAudioFetchBytes serves payload for every URL and counts the fetches.
func stubAudioFetchBytes(t *testing.T, payload []byte) *atomic.Int32 {
	t.Helper()
	var fetches atomic.Int32
	stubAudioFetch(t, func(_ context.Context, _ string, maxBytes int) (string, string, error) {
		fetches.Add(1)
		if maxBytes > 0 && len(payload) > maxBytes {
			return "", "", fmt.Errorf("resource exceeds %d-byte limit: %w", maxBytes, providerUtils.ErrFetchedBodyTooLarge)
		}
		return "audio/wav", base64.StdEncoding.EncodeToString(payload), nil
	})
	return &fetches
}

func responsesAudioBlock(url string) schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{
		Type:  schemas.ResponsesInputMessageContentBlockTypeAudio,
		Audio: &schemas.ResponsesInputMessageContentBlockAudio{URL: url, Format: "wav"},
	}
}

func responsesAudioURLRequest(url string) *schemas.BifrostResponsesRequest {
	role := schemas.ResponsesInputMessageRoleUser
	return &schemas.BifrostResponsesRequest{
		Model: "gemini-2.0-flash",
		Input: []schemas.ResponsesMessage{
			{
				Role:    &role,
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock(url)}},
			},
		},
	}
}

func TestResolveResponsesAudioURLsDownloadsAudioForConverter(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := responsesAudioURLRequest("https://audio.example/sample.wav")
	resolved, err := ResolveResponsesAudioURLs(ctx, request)
	require.NoError(t, err)
	require.Empty(t, request.Input[0].Content.ContentBlocks[0].Audio.Data, "the original request must survive for a retry")

	result, err := ToGeminiResponsesRequest(ctx, resolved)
	require.NoError(t, err)
	require.Len(t, result.Contents, 1)
	require.Len(t, result.Contents[0].Parts, 1)
	require.NotNil(t, result.Contents[0].Parts[0].InlineData)
	require.Equal(t, "audio/wav", result.Contents[0].Parts[0].InlineData.MIMEType)
	require.NotEmpty(t, result.Contents[0].Parts[0].InlineData.Data)
	require.Equal(t, int32(1), fetches.Load())
}

func TestResolveResponsesAudioURLsTakesFormatFromContentType(t *testing.T) {
	cases := []struct {
		name        string
		format      string
		contentType string
		wantMIME    string
	}{
		{name: "no format, audio content type", contentType: "audio/ogg", wantMIME: "audio/ogg"},
		{name: "no format, non-audio content type", contentType: "application/octet-stream", wantMIME: "audio/mpeg"},
		{name: "explicit format wins", format: "mp3", contentType: "audio/ogg", wantMIME: "audio/mp3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubAudioFetch(t, func(context.Context, string, int) (string, string, error) {
				return tc.contentType, base64.StdEncoding.EncodeToString([]byte("audio-bytes")), nil
			})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			request := responsesAudioURLRequest("https://audio.example/clip")
			request.Input[0].Content.ContentBlocks[0].Audio.Format = tc.format

			resolved, err := ResolveResponsesAudioURLs(ctx, request)
			require.NoError(t, err)
			require.Equal(t, tc.format, request.Input[0].Content.ContentBlocks[0].Audio.Format, "the caller's block must not change")
			result, err := ToGeminiResponsesRequest(ctx, resolved)
			require.NoError(t, err)
			require.Equal(t, tc.wantMIME, result.Contents[0].Parts[0].InlineData.MIMEType)
		})
	}
}

// TestAudioURLRequestsNormalizeUpstreamModel drives each provider route with a
// google/ model name and URL-only audio. The audio resolvers return a copy, so the
// converter's model normalization must still reach the request the URL is built from.
func TestAudioURLRequestsNormalizeUpstreamModel(t *testing.T) {
	stubAudioFetchBytes(t, []byte("audio-bytes"))

	var upstreamPath atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamPath.Store(r.URL.Path)
		body := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"modelVersion":"gemini-2.5-flash"}`
		if strings.Contains(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + body + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	provider := NewGeminiProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL},
	}, testNoopLogger{})
	key := schemas.Key{Value: *schemas.NewSecretVar("dummy-key")}
	audioURL := "https://audio.example/sample.wav"
	noopPostHook := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}
	finalizer := func(context.Context) {}
	drain := func(t *testing.T, stream chan *schemas.BifrostStreamChunk, bErr *schemas.BifrostError) {
		t.Helper()
		require.Nil(t, bErr)
		for chunk := range stream {
			require.Nil(t, chunk.BifrostError)
		}
	}
	chatRequest := func() *schemas.BifrostChatRequest {
		format := "wav"
		return &schemas.BifrostChatRequest{
			Model: "google/gemini-2.5-flash",
			Input: []schemas.ChatMessage{{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
					Type:       schemas.ChatContentBlockTypeInputAudio,
					InputAudio: &schemas.ChatInputAudio{URL: audioURL, Format: &format},
				}}},
			}},
		}
	}
	responsesRequest := func() *schemas.BifrostResponsesRequest {
		request := responsesAudioURLRequest(audioURL)
		request.Model = "google/gemini-2.5-flash"
		return request
	}

	for _, tc := range []struct {
		name   string
		method string
		call   func(t *testing.T, ctx *schemas.BifrostContext)
	}{
		{"chat", ":generateContent", func(t *testing.T, ctx *schemas.BifrostContext) {
			_, bErr := provider.ChatCompletion(ctx, key, chatRequest())
			require.Nil(t, bErr)
		}},
		{"chat stream", ":streamGenerateContent", func(t *testing.T, ctx *schemas.BifrostContext) {
			stream, bErr := provider.ChatCompletionStream(ctx, noopPostHook, finalizer, key, chatRequest())
			drain(t, stream, bErr)
		}},
		{"responses", ":generateContent", func(t *testing.T, ctx *schemas.BifrostContext) {
			_, bErr := provider.Responses(ctx, key, responsesRequest())
			require.Nil(t, bErr)
		}},
		{"responses stream", ":streamGenerateContent", func(t *testing.T, ctx *schemas.BifrostContext) {
			stream, bErr := provider.ResponsesStream(ctx, noopPostHook, finalizer, key, responsesRequest())
			drain(t, stream, bErr)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.call(t, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
			require.Equal(t, "/models/gemini-2.5-flash"+tc.method, upstreamPath.Load())
		})
	}
}

// The /anthropic ingress routed to Gemini with Pi's per-message effort: the top level pinned to
// "low", the active level in a trailing effort-only system message. Gemini has no per-message
// form, so the level in effect sets thinkingLevel and the empty system message is not sent.
func TestAnthropicPerMessageEffortReachesGeminiAsLevel(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	low := "low"
	req := &anthropic.AnthropicMessageRequest{
		Model:        "gemini/gemini-4-argon",
		MaxTokens:    16000,
		Thinking:     &anthropic.AnthropicThinking{Type: "adaptive"},
		OutputConfig: &anthropic.AnthropicOutputConfig{Effort: &low},
		Messages: []anthropic.AnthropicMessage{
			{Role: anthropic.AnthropicMessageRoleUser, Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("hi")}},
			{Role: anthropic.AnthropicMessageRoleSystem, Content: anthropic.AnthropicContent{ContentBlocks: []anthropic.AnthropicContentBlock{}}, OutputConfig: &anthropic.AnthropicMessageOutputConfig{Effort: schemas.Ptr("high")}},
		},
	}
	normalized := req.ToBifrostResponsesRequest(ctx)
	out, err := ToGeminiResponsesRequest(ctx, normalized)
	require.NoError(t, err)
	got := out.GenerationConfig.ThinkingConfig
	require.NotNil(t, got)
	require.NotNil(t, got.ThinkingLevel)
	assert.Equal(t, "high", *got.ThinkingLevel)
	assert.Nil(t, out.SystemInstruction, "the effort-only message must not become a system instruction")
	assert.Len(t, out.Contents, 1)
}

// TestExtractFunctionResponseOutput_KeepsSiblingFields pins which functionResponse.response
// shapes are unwrapped. Only the documented {"output": X} envelope is unwrapped; any sibling
// field (stderr, ok, budget, error, ...) means the whole object is the tool result, so it must
// survive intact. Before the fix, the "output" key was picked whenever present, and a null
// output collapsed to "" because unmarshalling JSON null into a Go string succeeds.
func TestExtractFunctionResponseOutput_KeepsSiblingFields(t *testing.T) {
	tests := []struct {
		name     string
		response string
		want     string
		wantJSON bool
	}{
		{name: "sole string output is unwrapped", response: `{"output":"hello"}`, want: "hello"},
		{name: "sole object output is unwrapped", response: `{"output":{"count":3}}`, want: `{"count":3}`, wantJSON: true},
		{name: "no output key keeps whole object", response: `{"temperature":22}`, want: `{"temperature":22}`, wantJSON: true},
		{
			name:     "null output with stderr sibling",
			response: `{"ok":false,"stdout":"","stderr":"SYNTHETIC_ERROR","output":null}`,
			want:     `{"ok":false,"stdout":"","stderr":"SYNTHETIC_ERROR","output":null}`,
			wantJSON: true,
		},
		{
			name:     "null output with stdout sibling",
			response: `{"ok":true,"stdout":"VISIBLE_MARKER\n","stderr":"","output":null}`,
			want:     `{"ok":true,"stdout":"VISIBLE_MARKER\n","stderr":"","output":null}`,
			wantJSON: true,
		},
		{
			name:     "object output with siblings",
			response: `{"ok":true,"stdout":"VISIBLE_MARKER\n","stderr":"DIAGNOSTIC","output":{"count":3},"budget":"Finish now."}`,
			want:     `{"ok":true,"stdout":"VISIBLE_MARKER\n","stderr":"DIAGNOSTIC","output":{"count":3},"budget":"Finish now."}`,
			wantJSON: true,
		},
		{
			name:     "output with error sibling",
			response: `{"output":"partial","error":"timeout"}`,
			want:     `{"output":"partial","error":"timeout"}`,
			wantJSON: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractFunctionResponseOutput(&FunctionResponse{Name: "run", Response: json.RawMessage(tt.response)})
			if tt.wantJSON {
				assert.JSONEq(t, tt.want, got)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestToGeminiResponsesRequestRejectsUnresolvedAudioURL(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := ToGeminiResponsesRequest(ctx, responsesAudioURLRequest("http://127.0.0.1:1/audio.wav"))
	require.ErrorIs(t, err, errUnresolvedAudioURL)
}

// Gemini takes only images, PDF and plain text in functionResponse.parts, so audio a
// tool returns is never fetched or sent, on any model: it becomes a text placeholder.
func TestResponsesToolOutputAudioBecomesPlaceholder(t *testing.T) {
	var downloads atomic.Int32
	stubAudioFetch(t, func(context.Context, string, int) (string, string, error) {
		downloads.Add(1)
		return "", "", errors.New("gone")
	})
	const deadURL = "https://audio.example/gone.wav"
	inline := schemas.ResponsesMessageContentBlock{
		Type:  schemas.ResponsesInputMessageContentBlockTypeAudio,
		Audio: &schemas.ResponsesInputMessageContentBlockAudio{Data: base64.StdEncoding.EncodeToString([]byte("audio-bytes")), Format: "wav"},
	}

	for _, tc := range []struct {
		name  string
		model string
		block schemas.ResponsesMessageContentBlock
	}{
		{"url without tool media", "gemini-2.5-flash", responsesAudioBlock(deadURL)},
		{"url with tool media", "gemini-3-pro-preview", responsesAudioBlock(deadURL)},
		{"flat with tool media", "gemini-3-pro-preview", schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeAudio, AudioURL: schemas.Ptr("data:audio/wav;base64,QUJD")}},
		{"inline with tool media", "gemini-3-pro-preview", inline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			downloads.Store(0)
			callID := "call_1"
			functionName := "fetch_audio"
			callType := schemas.ResponsesMessageTypeFunctionCall
			outputType := schemas.ResponsesMessageTypeFunctionCallOutput
			role := schemas.ResponsesInputMessageRoleUser
			prompt := "transcribe it"
			request := &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    tc.model,
				Input: []schemas.ResponsesMessage{
					{
						Role:    &role,
						Content: &schemas.ResponsesMessageContent{ContentStr: &prompt},
					},
					{
						Type: &callType,
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: &callID,
							Name:   &functionName,
						},
					},
					{
						Type: &outputType,
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: &callID,
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{tc.block},
							},
						},
					},
				},
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resolved, err := ResolveResponsesAudioURLs(ctx, request)
			require.NoError(t, err, "an unreachable tool output URL must not fail the request")
			require.Zero(t, downloads.Load())

			result, err := ToGeminiResponsesRequest(ctx, resolved)
			require.NoError(t, err)
			payload, err := sonic.Marshal(result)
			require.NoError(t, err)
			require.Contains(t, string(payload), "[audio/wav")
			require.Contains(t, string(payload), "returned by the tool, not shown]")
			require.NotContains(t, string(payload), "QUJD")
			require.NotContains(t, string(payload), deadURL)
			require.NotContains(t, string(payload), `"inlineData"`)
			require.NotContains(t, string(payload), `"inline_data"`)
			require.NotContains(t, string(payload), `"fileData"`)
		})
	}
}

// An input_image tool output block that also carries a stray input_audio field is still an image:
// the audio exclusion goes by the block's type, so the image reaches functionResponse.parts.
func TestResponsesToolOutputImageWithStrayAudioStaysImage(t *testing.T) {
	imageURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("png-bytes"))
	callID := "call_1"
	functionName := "screenshot"
	callType := schemas.ResponsesMessageTypeFunctionCall
	outputType := schemas.ResponsesMessageTypeFunctionCallOutput
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-3-pro-preview",
		Input: []schemas.ResponsesMessage{
			{
				Type:                 &callType,
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: &callID, Name: &functionName},
			},
			{
				Type: &outputType,
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: &callID,
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{{
							Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
							ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &imageURL},
							Audio:                                  &schemas.ResponsesInputMessageContentBlockAudio{Data: base64.StdEncoding.EncodeToString([]byte("audio-bytes")), Format: "wav"},
						}},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := ToGeminiResponsesRequest(ctx, request)
	require.NoError(t, err)
	payload, err := sonic.Marshal(result)
	require.NoError(t, err)
	require.Contains(t, string(payload), base64.StdEncoding.EncodeToString([]byte("png-bytes")))
	require.Contains(t, string(payload), "image/png")
	require.NotContains(t, string(payload), "returned by the tool, not shown]")
}

func TestResolveResponsesAudioURLsStillFailsOnMessageAudioWithoutToolMedia(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := responsesAudioURLRequest("http://169.254.169.254/audio.mp3")
	request.Provider = schemas.Gemini
	request.Model = "gemini-2.5-flash"
	_, err := ResolveResponsesAudioURLs(ctx, request)
	require.Error(t, err)
	require.True(t, providerUtils.IsInvalidRequestError(err), "a refused audio URL is the caller's input and must map to a 400: %v", err)
	require.Contains(t, err.Error(), "input[0].content[0]")
}

func TestResolveInteractionsAudioURLsSkipsSystemAndDeveloperAudio(t *testing.T) {
	for _, role := range []schemas.ResponsesMessageRoleType{schemas.ResponsesInputMessageRoleSystem, schemas.ResponsesInputMessageRoleDeveloper} {
		t.Run(string(role), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			request := responsesAudioURLRequest("http://169.254.169.254/audio.mp3")
			request.Input[0].Role = schemas.Ptr(role)

			resolved, err := resolveInteractionsAudioURLs(ctx, request)
			require.NoError(t, err, "Interactions drops system and developer audio, so its URL is never fetched")
			require.Same(t, request, resolved)

			_, err = ResolveResponsesAudioURLs(ctx, request)
			require.Error(t, err, "generateContent keeps system audio and must still resolve it")
		})
	}
}

// Claude-signed reasoning is removed before conversion even without a type, so its audio must not be fetched.
func TestResolveAudioURLsSkipsUntypedClaudeReasoning(t *testing.T) {
	userRole := schemas.ResponsesInputMessageRoleUser
	audio := &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock(refusedAudioURL)}}
	for name, resolve := range map[string]func(*schemas.BifrostContext, *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesRequest, error){
		"generateContent": ResolveResponsesAudioURLs,
		"interactions":    resolveInteractionsAudioURLs,
	} {
		t.Run(name, func(t *testing.T) {
			fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			request := &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.5-flash",
				Input: []schemas.ResponsesMessage{
					{
						ResponsesReasoning: &schemas.ResponsesReasoning{
							EncryptedContent: schemas.Ptr(schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, "c2ln")),
						},
						Content: audio,
					},
					{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")}},
				},
			}

			resolved, err := resolve(ctx, request)
			require.NoError(t, err)
			require.Same(t, request, resolved)
			require.Zero(t, fetches.Load())
		})
	}
}

// An Anthropic-family model keeps Claude-signed reasoning, so audio on an untyped item is sent and must be
// resolved. generateContent reads the family from the alias too, Interactions from the model name alone.
func TestResolveAudioURLsKeepsUntypedClaudeReasoningForAnthropicFamily(t *testing.T) {
	alias := &schemas.ResolvedAlias{Key: "voice", Config: &schemas.AliasConfig{ModelID: "gemini-2.5-flash", ModelFamily: schemas.Ptr(schemas.ModelFamilyAnthropic)}}
	for name, tc := range map[string]struct {
		interactions bool
		model        string
		alias        *schemas.ResolvedAlias
		fetches      int32
	}{
		"generateContent alias":      {model: "gemini-2.5-flash", alias: alias, fetches: 1},
		"generateContent model name": {model: "claude-sonnet-4-5", fetches: 1},
		"interactions model name":    {interactions: true, model: "claude-sonnet-4-5", fetches: 1},
		"interactions alias":         {interactions: true, model: "gemini-2.5-flash", alias: alias},
	} {
		t.Run(name, func(t *testing.T) {
			fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.alias != nil {
				ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, tc.alias)
			}
			request := &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    tc.model,
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						ResponsesReasoning: &schemas.ResponsesReasoning{
							EncryptedContent: schemas.Ptr(schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, "c2ln")),
						},
						Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock(refusedAudioURL)}},
					},
					{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")}},
				},
			}

			resolved, err := resolveResponsesRequestAudioURLs(ctx, request, tc.interactions)
			require.NoError(t, err)
			require.Equal(t, tc.fetches, fetches.Load())
			if tc.interactions {
				_, err = ToGeminiInteractionsRequest(resolved)
			} else {
				_, err = ToGeminiResponsesRequest(ctx, resolved)
			}
			require.NoError(t, err)
		})
	}
}

// Interactions builds a function_call step from its call fields, so audio in its content must not be fetched.
func TestResolveInteractionsAudioURLsSkipsFunctionCallContent(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-2.5-flash",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock(refusedAudioURL)}},
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr("call_1"),
				Name:      schemas.Ptr("transcribe"),
				Arguments: schemas.Ptr("{}"),
			},
		}},
	}

	resolved, err := resolveInteractionsAudioURLs(ctx, request)
	require.NoError(t, err)
	require.Same(t, request, resolved)
	require.Zero(t, fetches.Load())

	converted, err := ToGeminiInteractionsRequest(resolved)
	require.NoError(t, err)
	require.Len(t, converted.Input.Items, 1)
	require.Equal(t, GeminiInteractionsStepFunctionCall, converted.Input.Items[0].Type)
}

func TestResolveInteractionsAudioURLsStillResolvesUserAudio(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := responsesAudioURLRequest("https://audio.example/sample.wav")
	system := schemas.ResponsesInputMessageRoleSystem
	request.Input = append([]schemas.ResponsesMessage{{
		Role:    &system,
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock("https://audio.example/system.wav")}},
	}}, request.Input...)

	resolved, err := resolveInteractionsAudioURLs(ctx, request)
	require.NoError(t, err)
	require.Empty(t, resolved.Input[0].Content.ContentBlocks[0].Audio.Data)
	require.NotEmpty(t, resolved.Input[1].Content.ContentBlocks[0].Audio.Data)
	require.Equal(t, int32(1), fetches.Load())
}

func TestResolveResponsesAudioURLsReasoningItems(t *testing.T) {
	t.Run("reasoning item with ResponsesReasoning skips audio on generateContent and interactions", func(t *testing.T) {
		fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		reasoningType := schemas.ResponsesMessageTypeReasoning
		assistantRole := schemas.ResponsesInputMessageRoleAssistant
		userRole := schemas.ResponsesInputMessageRoleUser
		prompt := "continue"
		request := &schemas.BifrostResponsesRequest{
			Model: "gemini-2.5-flash",
			Input: []schemas.ResponsesMessage{
				{
					Type: &reasoningType,
					Role: &assistantRole,
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary: []schemas.ResponsesReasoningSummary{{
							Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
							Text: "thought text",
						}},
					},
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock(refusedAudioURL)},
					},
				},
				{
					Role:    &userRole,
					Content: &schemas.ResponsesMessageContent{ContentStr: &prompt},
				},
			},
		}

		resolved, err := ResolveResponsesAudioURLs(ctx, request)
		require.NoError(t, err)
		require.Same(t, request, resolved)
		require.Zero(t, fetches.Load())

		converted, err := ToGeminiResponsesRequest(ctx, resolved)
		require.NoError(t, err)
		require.Len(t, converted.Contents, 2)
		require.Equal(t, "thought text", converted.Contents[0].Parts[0].Text)
		require.True(t, converted.Contents[0].Parts[0].Thought)
		require.Nil(t, converted.Contents[0].Parts[0].InlineData)

		resolvedInteractions, err := resolveInteractionsAudioURLs(ctx, request)
		require.NoError(t, err)
		require.Same(t, request, resolvedInteractions)
		require.Zero(t, fetches.Load())

		interactionsReq, err := ToGeminiInteractionsRequest(resolvedInteractions)
		require.NoError(t, err)
		require.NotNil(t, interactionsReq.Input)
		require.Len(t, interactionsReq.Input.Items, 2)
		require.Equal(t, GeminiInteractionsStepThought, interactionsReq.Input.Items[0].Type)
	})

	t.Run("reasoning item with system role and ResponsesReasoning is skipped before system branch", func(t *testing.T) {
		fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		reasoningType := schemas.ResponsesMessageTypeReasoning
		systemRole := schemas.ResponsesInputMessageRoleSystem
		userRole := schemas.ResponsesInputMessageRoleUser
		prompt := "hello"
		request := &schemas.BifrostResponsesRequest{
			Model: "gemini-2.5-flash",
			Input: []schemas.ResponsesMessage{
				{
					Type: &reasoningType,
					Role: &systemRole,
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary: []schemas.ResponsesReasoningSummary{{
							Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
							Text: "thought text",
						}},
					},
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock(refusedAudioURL)},
					},
				},
				{
					Role:    &userRole,
					Content: &schemas.ResponsesMessageContent{ContentStr: &prompt},
				},
			},
		}

		resolved, err := ResolveResponsesAudioURLs(ctx, request)
		require.NoError(t, err)
		require.Same(t, request, resolved)
		require.Zero(t, fetches.Load())

		_, err = ToGeminiResponsesRequest(ctx, resolved)
		require.NoError(t, err)
	})

	t.Run("reasoning item with nil ResponsesReasoning is resolved on generateContent and skipped on interactions", func(t *testing.T) {
		fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		reasoningType := schemas.ResponsesMessageTypeReasoning
		userRole := schemas.ResponsesInputMessageRoleUser
		prompt := "after"
		request := &schemas.BifrostResponsesRequest{
			Model: "gemini-2.5-flash",
			Input: []schemas.ResponsesMessage{
				{
					Type:    &reasoningType,
					Role:    &userRole,
					Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock("https://audio.example/sample.wav")}},
				},
				{
					Role:    &userRole,
					Content: &schemas.ResponsesMessageContent{ContentStr: &prompt},
				},
			},
		}

		resolved, err := ResolveResponsesAudioURLs(ctx, request)
		require.NoError(t, err)
		require.NotSame(t, request, resolved)
		require.Equal(t, int32(1), fetches.Load())

		converted, err := ToGeminiResponsesRequest(ctx, resolved)
		require.NoError(t, err)
		require.Len(t, converted.Contents, 2)
		require.NotNil(t, converted.Contents[0].Parts[0].InlineData)

		// Interactions discards a reasoning item with nil ResponsesReasoning, so its audio URL is skipped.
		fetches.Store(0)
		deadRequest := &schemas.BifrostResponsesRequest{
			Model: "gemini-2.5-flash",
			Input: []schemas.ResponsesMessage{
				{
					Type:    &reasoningType,
					Role:    &userRole,
					Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock(refusedAudioURL)}},
				},
				{
					Role:    &userRole,
					Content: &schemas.ResponsesMessageContent{ContentStr: &prompt},
				},
			},
		}
		resolvedInteractions, err := resolveInteractionsAudioURLs(ctx, deadRequest)
		require.NoError(t, err)
		require.Same(t, deadRequest, resolvedInteractions)
		require.Zero(t, fetches.Load())

		interactionsReq, err := ToGeminiInteractionsRequest(resolvedInteractions)
		require.NoError(t, err)
		require.NotNil(t, interactionsReq.Input)
		require.Len(t, interactionsReq.Input.Items, 1)
		require.Equal(t, GeminiInteractionsStepUserInput, interactionsReq.Input.Items[0].Type)
	})
}

// Trailing unsigned reasoning is trimmed before conversion, so its audio must not be fetched.
func TestResolveResponsesAudioURLsSkipsTrimmedTrailingReasoning(t *testing.T) {
	reasoningType := schemas.ResponsesMessageTypeReasoning
	userRole := schemas.ResponsesInputMessageRoleUser
	const model = "gemini-2.5-flash"
	user := schemas.ResponsesMessage{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")}}
	audioReasoning := schemas.ResponsesMessage{
		Type:    &reasoningType,
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock(refusedAudioURL)}},
	}
	claudeReasoning := schemas.ResponsesMessage{
		Type: &reasoningType,
		ResponsesReasoning: &schemas.ResponsesReasoning{
			EncryptedContent: schemas.Ptr(schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, "c2ln")),
		},
	}

	for _, tc := range []struct {
		name  string
		input []schemas.ResponsesMessage
	}{
		{"last item", []schemas.ResponsesMessage{user, audioReasoning}},
		{"followed by dropped Claude reasoning", []schemas.ResponsesMessage{user, audioReasoning, claudeReasoning}},
		{"after dropped Claude reasoning", []schemas.ResponsesMessage{claudeReasoning, user, audioReasoning}},
	} {
		for _, provider := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
			t.Run(tc.name+"/"+string(provider), func(t *testing.T) {
				fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				request := &schemas.BifrostResponsesRequest{Provider: provider, Model: model, Input: tc.input}

				resolved, err := ResolveResponsesAudioURLs(ctx, request)
				require.NoError(t, err)
				require.Same(t, request, resolved)
				require.Zero(t, fetches.Load())

				converted, err := ToGeminiResponsesRequest(ctx, resolved)
				require.NoError(t, err)
				require.Len(t, converted.Contents, 1)
				require.Equal(t, "hello", converted.Contents[0].Parts[0].Text)
			})
		}
	}

	// The effort-only item is dropped first, which leaves reasoning-only input, and that is never trimmed.
	for _, provider := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
		t.Run("resolved after a dropped effort-only item/"+string(provider), func(t *testing.T) {
			fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
			systemRole := schemas.ResponsesInputMessageRoleSystem
			effort := schemas.ResponsesMessage{Role: &systemRole, OutputConfig: &schemas.ResponsesMessageOutputConfig{Effort: schemas.Ptr("low")}}
			require.True(t, effort.IsEffortOnlySystemItem())
			kept := audioReasoning
			kept.Content = &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock("https://audio.example/sample.wav")}}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			request := &schemas.BifrostResponsesRequest{Provider: provider, Model: model, Input: []schemas.ResponsesMessage{effort, kept}}

			resolved, err := ResolveResponsesAudioURLs(ctx, request)
			require.NoError(t, err)
			require.Equal(t, int32(1), fetches.Load())

			converted, err := ToGeminiResponsesRequest(ctx, resolved)
			require.NoError(t, err)
			require.Len(t, converted.Contents, 1)
			require.NotNil(t, converted.Contents[0].Parts[0].InlineData)
		})
	}

	t.Run("resolved when the model supports prefill", func(t *testing.T) {
		fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
		schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities {
			return &schemas.ModelCapabilities{SupportsAssistantPrefill: schemas.Ptr(true)}
		})
		t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		kept := audioReasoning
		kept.Content = &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{responsesAudioBlock("https://audio.example/sample.wav")}}
		request := &schemas.BifrostResponsesRequest{Provider: schemas.Gemini, Model: model, Input: []schemas.ResponsesMessage{user, kept}}

		_, err := ResolveResponsesAudioURLs(ctx, request)
		require.NoError(t, err)
		require.Equal(t, int32(1), fetches.Load())
	})
}

func TestResolveResponsesAudioURLsLeavesTextRequestUntouched(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	text := "hello"
	role := schemas.ResponsesInputMessageRoleUser
	request := &schemas.BifrostResponsesRequest{
		Model: "gemini-2.0-flash",
		Input: []schemas.ResponsesMessage{
			{
				Role: &role,
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: &text},
				}},
			},
		},
	}
	var resolved *schemas.BifrostResponsesRequest
	allocs := testing.AllocsPerRun(100, func() {
		resolved, _ = ResolveResponsesAudioURLs(ctx, request)
	})
	require.Same(t, request, resolved)
	require.Zero(t, allocs)
}

// TestGenAIFunctionResponseSiblingFieldsSurviveRoundTrip drives the /genai converting route
// end to end: GenAI request -> Bifrost Responses request -> outbound Gemini request. Every
// field the client put in functionResponse.response must reach the upstream.
func TestGenAIFunctionResponseSiblingFieldsSurviveRoundTrip(t *testing.T) {
	tests := []struct {
		name     string
		response string
		want     string
	}{
		{
			name:     "execution error",
			response: `{"ok":false,"stdout":"","stderr":"SYNTHETIC_ERROR","output":null}`,
			want:     `{"output":{"ok":false,"stdout":"","stderr":"SYNTHETIC_ERROR","output":null}}`,
		},
		{
			name:     "printed text",
			response: `{"ok":true,"stdout":"VISIBLE_MARKER\n","stderr":"","output":null}`,
			want:     `{"output":{"ok":true,"stdout":"VISIBLE_MARKER\n","stderr":"","output":null}}`,
		},
		{
			name:     "expression and siblings",
			response: `{"ok":true,"stdout":"VISIBLE_MARKER\n","stderr":"DIAGNOSTIC","output":{"count":3},"budget":"Finish now."}`,
			want:     `{"output":{"ok":true,"stdout":"VISIBLE_MARKER\n","stderr":"DIAGNOSTIC","output":{"count":3},"budget":"Finish now."}}`,
		},
		{
			name:     "budget",
			response: `{"ok":false,"stdout":"","stderr":"","output":null,"budget":"Finish now."}`,
			want:     `{"output":{"ok":false,"stdout":"","stderr":"","output":null,"budget":"Finish now."}}`,
		},
		{
			name:     "sole output envelope is unchanged",
			response: `{"output":{"count":3}}`,
			want:     `{"output":{"count":3}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			genaiReq := &GeminiGenerationRequest{
				Model: "gemini-2.5-flash",
				Contents: []Content{
					{Role: "user", Parts: []*Part{{Text: "Run the code."}}},
					{Role: "model", Parts: []*Part{{FunctionCall: &FunctionCall{ID: "call_1", Name: "run", Args: json.RawMessage(`{"code":"1+2"}`)}}}},
					{Role: "user", Parts: []*Part{{FunctionResponse: &FunctionResponse{ID: "call_1", Name: "run", Response: json.RawMessage(tt.response)}}}},
				},
			}
			bifrostReq := genaiReq.ToBifrostResponsesRequest(ctx)
			require.NotNil(t, bifrostReq)
			bifrostReq.Provider = schemas.Gemini

			out, err := ToGeminiResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			require.NotNil(t, out)

			var got []string
			for _, content := range out.Contents {
				for _, part := range content.Parts {
					if part != nil && part.FunctionResponse != nil {
						got = append(got, string(part.FunctionResponse.Response))
					}
				}
			}
			require.Len(t, got, 1)
			assert.JSONEq(t, tt.want, got[0])
		})
	}
}

// GenAI clients (e.g. Antigravity) omit functionCall.id; minted call IDs must be unique and
// each functionResponse must pair with the oldest unanswered call of the same name.
// A /genai client history names its calls in many ways: no ID, plain, repeated, holding "_ts_", ending
// in "_ts", a pre-strip "<id>_ts_<sig>", or a look-alike of another call's joined form. Every response
// must pair with the call it answers, internally and on Gemini and Anthropic egress, and every call
// must keep its signature. The generator walks those shapes, signedness, response forms and orders,
// and skips only histories where the client's own IDs and names cannot tell two calls apart.
func TestGenAIPairerResolvesEveryCallIDShape(t *testing.T) {
	shapes := []string{"none", "plain", "dup", "dupts", "endts", "midts", "legacy", "lookalike"}
	forms := []string{"bare", "joined", "none"}
	type genCall struct {
		id, name string
		sig      []byte
		turn     int
	}
	type genResp struct {
		id       string
		intended int
	}
	clientID := func(shape string, c int, sig []byte) string {
		switch shape {
		case "plain":
			return fmt.Sprintf("id%d", c)
		case "dup":
			return "x"
		case "dupts":
			return "r_ts"
		case "endts":
			return fmt.Sprintf("e%d_ts", c)
		case "midts":
			return fmt.Sprintf("a%d_ts_b", c)
		case "legacy":
			if len(sig) > 0 {
				return joinThoughtSignature(fmt.Sprintf("l%d", c), sig)
			}
			return fmt.Sprintf("l%d_ts_", c) + base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("s%d", c)))
		case "lookalike":
			return "x_ts_" + base64.RawURLEncoding.EncodeToString([]byte("s1"))
		}
		return ""
	}
	// wantSig is the signature a call must keep: its own, else one recovered from a pre-strip joined ID.
	wantSig := func(c genCall) []byte {
		if len(c.sig) > 0 {
			return c.sig
		}
		return signatureFromJoinedID(c.id)
	}
	// aliasesOf are the other forms a client may answer a call by; its own ID always wins over them.
	aliasesOf := func(c genCall) []string {
		sig := wantSig(c)
		if c.id == "" || len(sig) == 0 {
			return nil
		}
		if isJoinedThoughtSignatureID(c.id, sig) {
			return []string{providerUtils.StripThoughtSignature(c.id)}
		}
		return []string{joinThoughtSignature(c.id, sig)}
	}
	namesOf := func(c genCall) []string {
		if c.id == "" {
			return nil
		}
		return append([]string{c.id}, aliasesOf(c)...)
	}

	run := func(t *testing.T, label string, calls []genCall, resps [][]genResp) (checked bool) {
		// Skip histories the client left ambiguous: a response that could mean an earlier open call.
		explicit := map[string]bool{}
		for _, turn := range resps {
			for _, r := range turn {
				if r.id != "" {
					explicit[r.id] = true
				}
			}
		}
		answered := map[int]bool{}
		for turn, rs := range resps {
			for _, r := range rs {
				oldest := -1
				if r.id != "" {
					// The oldest open call whose own ID it is, else the oldest open call it aliases.
					for _, exact := range []bool{true, false} {
						for j, c := range calls {
							if oldest == -1 && c.turn <= turn && !answered[j] &&
								((exact && c.id == r.id) || (!exact && slices.Contains(aliasesOf(c), r.id))) {
								oldest = j
							}
						}
					}
				}
				for j, c := range calls {
					if r.id != "" || c.turn > turn || answered[j] {
						continue
					}
					match := false
					{
						named := false
						for _, n := range namesOf(c) {
							named = named || explicit[n]
						}
						match = c.name == calls[r.intended].name && !named
					}
					if match {
						oldest = j
						break
					}
				}
				if oldest != r.intended {
					return false
				}
				answered[r.intended] = true
			}
		}

		var contents []Content
		for turn, rs := range resps {
			var model, user []*Part
			for _, c := range calls {
				if c.turn == turn {
					model = append(model, &Part{FunctionCall: &FunctionCall{ID: c.id, Name: c.name, Args: json.RawMessage(`{}`)}, ThoughtSignature: c.sig})
				}
			}
			for _, r := range rs {
				user = append(user, &Part{FunctionResponse: &FunctionResponse{ID: r.id, Name: calls[r.intended].name,
					Response: json.RawMessage(fmt.Sprintf(`{"output":"%d"}`, r.intended))}})
			}
			contents = append(contents, Content{Role: "model", Parts: model}, Content{Role: "user", Parts: user})
		}

		// Every result must survive each stage exactly once; a duplicate must not hide a missing one.
		var want []int
		for _, rs := range resps {
			for _, r := range rs {
				want = append(want, r.intended)
			}
		}
		slices.Sort(want)
		survives := func(stage string, got []int) {
			slices.Sort(got)
			require.Equal(t, want, got, "%s: results lost or duplicated at %s", label, stage)
		}

		msgs := convertGeminiContentsToResponsesMessages(contents)
		var internal []string
		for _, m := range msgs {
			if *m.Type == schemas.ResponsesMessageTypeFunctionCall {
				internal = append(internal, *m.ResponsesToolMessage.CallID)
			}
		}
		require.Len(t, internal, len(calls), label)
		bases := map[string]bool{}
		for _, id := range internal {
			base := providerUtils.StripThoughtSignature(id)
			require.False(t, bases[base], "%s: internal call ids share base %q: %v", label, base, internal)
			bases[base] = true
		}
		var internalResults []int
		for _, m := range msgs {
			if *m.Type == schemas.ResponsesMessageTypeFunctionCallOutput {
				var k int
				fmt.Sscan(*m.ResponsesToolMessage.Output.ResponsesToolCallOutputStr, &k)
				internalResults = append(internalResults, k)
				require.Equal(t, internal[k], *m.ResponsesToolMessage.CallID, "%s: output for call %d paired with another call", label, k)
			}
		}
		survives("the neutral request", internalResults)

		// Gemini replay: distinct IDs, results pair by ID, each call keeps its own signature.
		toGemini, _, err := convertResponsesMessagesToGeminiContents(msgs, "gemini-3-pro-preview", schemas.Gemini)
		require.NoError(t, err, label)
		var gCalls []*Part
		gResp := map[int]string{}
		var geminiResults []int
		for _, c := range toGemini {
			for _, p := range c.Parts {
				switch {
				case p.FunctionCall != nil:
					gCalls = append(gCalls, p)
				case p.FunctionResponse != nil:
					k := int(gjson.GetBytes(p.FunctionResponse.Response, "output").Int())
					geminiResults = append(geminiResults, k)
					gResp[k] = p.FunctionResponse.ID
				}
			}
		}
		require.Len(t, gCalls, len(calls), label)
		survives("Gemini replay", geminiResults)
		for k, p := range gCalls {
			require.NotContains(t, p.FunctionCall.ID, thoughtSignatureSeparator, label)
			for j := range gCalls[:k] {
				require.NotEqual(t, gCalls[j].FunctionCall.ID, p.FunctionCall.ID, "%s: Gemini call ids collide", label)
			}
			if id, ok := gResp[k]; ok {
				require.Equal(t, p.FunctionCall.ID, id, "%s: Gemini result for call %d names another call", label, k)
			}
			if sig := wantSig(calls[k]); len(sig) > 0 {
				require.Equal(t, sig, []byte(p.ThoughtSignature), "%s: call %d lost its signature", label, k)
			}
		}

		// Anthropic replay: tool_use ids unique, each tool_result names its own tool_use.
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		input := append([]schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("go")}}}, msgs...)
		toAnthropic, err := anthropic.ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-haiku-4-5", Input: input})
		require.NoError(t, err, label)
		body, err := json.Marshal(toAnthropic.Messages)
		require.NoError(t, err)
		var useIDs []string
		resultFor := map[int]string{}
		var anthropicResults []int
		for _, block := range gjson.GetBytes(body, "#.content|@flatten").Array() {
			switch block.Get("type").String() {
			case "tool_use":
				require.NotContains(t, useIDs, block.Get("id").String(), "%s: duplicate tool_use id", label)
				useIDs = append(useIDs, block.Get("id").String())
			case "tool_result":
				text := block.Get("content").String()
				if block.Get("content").IsArray() {
					text = block.Get("content.0.text").String()
				}
				var k int
				fmt.Sscan(text, &k)
				anthropicResults = append(anthropicResults, k)
				resultFor[k] = block.Get("tool_use_id").String()
			}
		}
		require.Len(t, useIDs, len(calls), label)
		survives("Anthropic replay", anthropicResults)
		for k, id := range resultFor {
			require.Equal(t, useIDs[k], id, "%s: Anthropic tool_result for call %d names another tool_use", label, k)
		}
		return true
	}

	build := func(turns int, shape []string, signed []bool, form []string, reverse []bool, sameName bool) (string, []genCall, [][]genResp, bool) {
		calls := make([]genCall, 0, 2*turns)
		for c := 0; c < 2*turns; c++ {
			var sig []byte
			if signed[c] {
				sig = []byte(fmt.Sprintf("s%d", c))
			}
			name := fmt.Sprintf("f%d", c%2)
			if sameName {
				name = "f"
			}
			calls = append(calls, genCall{id: clientID(shape[c], c, sig), name: name, sig: sig, turn: c / 2})
		}
		resps := make([][]genResp, turns)
		for c := range calls {
			id := ""
			switch form[c] {
			case "bare":
				id = calls[c].id
			case "joined":
				if len(calls[c].sig) == 0 || calls[c].id == "" || isJoinedThoughtSignatureID(calls[c].id, calls[c].sig) {
					return "", nil, nil, false // same as bare; skip the duplicate combination
				}
				id = joinThoughtSignature(calls[c].id, calls[c].sig)
			}
			resps[calls[c].turn] = append(resps[calls[c].turn], genResp{id: id, intended: c})
		}
		for turn := range resps {
			if reverse[turn] {
				slices.Reverse(resps[turn])
			}
		}
		label := fmt.Sprintf("shapes=%v signed=%v forms=%v reverse=%v sameName=%v", shape, signed, form, reverse, sameName)
		return label, calls, resps, true
	}

	checked, total := 0, 0
	// Every one-turn history.
	for _, s0 := range shapes {
		for _, s1 := range shapes {
			for sg := 0; sg < 4; sg++ {
				for _, f0 := range forms {
					for _, f1 := range forms {
						for _, rev := range []bool{false, true} {
							for _, same := range []bool{false, true} {
								label, calls, resps, ok := build(1, []string{s0, s1}, []bool{sg&1 != 0, sg&2 != 0}, []string{f0, f1}, []bool{rev}, same)
								if !ok {
									continue
								}
								total++
								if run(t, label, calls, resps) {
									checked++
								}
							}
						}
					}
				}
			}
		}
	}
	// A seeded sample of two-turn histories, where IDs repeat across turns.
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 6000; i++ {
		pick := func(xs []string) string { return xs[rng.IntN(len(xs))] }
		shape := []string{pick(shapes), pick(shapes), pick(shapes), pick(shapes)}
		form := []string{pick(forms), pick(forms), pick(forms), pick(forms)}
		signed := []bool{rng.IntN(2) == 0, rng.IntN(2) == 0, rng.IntN(2) == 0, rng.IntN(2) == 0}
		label, calls, resps, ok := build(2, shape, signed, form, []bool{rng.IntN(2) == 0, rng.IntN(2) == 0}, rng.IntN(2) == 0)
		if !ok {
			continue
		}
		total++
		if run(t, label, calls, resps) {
			checked++
		}
	}
	t.Logf("checked %d of %d generated histories; the rest are ambiguous in the client's own IDs", checked, total)
	require.Greater(t, checked, total/2, "the generator should mostly produce unambiguous histories")
}

// One named case per review finding on the joined-signature ID format; the generators above cover
// their neighbours.
func TestGeminiCallIDReviewFindings(t *testing.T) {
	sig := []byte("sig") // joins as "_ts_c2ln"
	call := func(id, name string, signed bool) *Part {
		p := &Part{FunctionCall: &FunctionCall{ID: id, Name: name, Args: json.RawMessage(`{}`)}}
		if signed {
			p.ThoughtSignature = sig
		}
		return p
	}
	answer := func(id, name string, k int) *Part {
		return &Part{FunctionResponse: &FunctionResponse{ID: id, Name: name, Response: json.RawMessage(fmt.Sprintf(`{"output":"%d"}`, k))}}
	}
	pairs := func(t *testing.T, contents []Content, wantCalls int) {
		msgs := convertGeminiContentsToResponsesMessages(contents)
		var ids []string
		for _, m := range msgs {
			switch *m.Type {
			case schemas.ResponsesMessageTypeFunctionCall:
				require.NotContains(t, ids, *m.ResponsesToolMessage.CallID, "duplicate call id")
				ids = append(ids, *m.ResponsesToolMessage.CallID)
			case schemas.ResponsesMessageTypeFunctionCallOutput:
				var k int
				fmt.Sscan(*m.ResponsesToolMessage.Output.ResponsesToolCallOutputStr, &k)
				assert.Equal(t, ids[k], *m.ResponsesToolMessage.CallID, "result %d paired with another call", k)
			}
		}
		require.Len(t, ids, wantCalls)
	}

	t.Run("distinct upstream ids sharing the text before _ts_ stay distinct on /genai", func(t *testing.T) {
		resp := &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			call("search_ts_a", "search", false), call("search_ts_b", "search", false)}}}}}
		calls := genaiFunctionCallParts(ToGeminiResponsesResponse(resp.ToResponsesBifrostResponsesResponse()))
		require.Len(t, calls, 2)
		assert.NotEqual(t, calls[0].FunctionCall.ID, calls[1].FunctionCall.ID)
	})
	t.Run("a call answered by its joined id stays out of the id-less queue, in both orders", func(t *testing.T) {
		for _, reverse := range []bool{false, true} {
			answers := []*Part{answer("a"+thoughtSignatureSeparator+"c2ln", "read_file", 0), answer("", "read_file", 1)}
			if reverse {
				slices.Reverse(answers)
			}
			pairs(t, []Content{{Role: "model", Parts: []*Part{call("a", "read_file", true), call("", "read_file", false)}}, {Role: "user", Parts: answers}}, 2)
		}
	})
	t.Run("a signed call ending in _ts releases its id for a later unsigned reuse", func(t *testing.T) {
		pairs(t, []Content{
			{Role: "model", Parts: []*Part{call("read_ts", "read", true)}}, {Role: "user", Parts: []*Part{answer("read_ts", "read", 0)}},
			{Role: "model", Parts: []*Part{call("read_ts", "read", false)}}, {Role: "user", Parts: []*Part{answer("read_ts", "read", 1)}},
		}, 2)
	})
	t.Run("a signed call's joined id never equals a sibling's supplied id", func(t *testing.T) {
		pairs(t, []Content{
			{Role: "model", Parts: []*Part{call("x", "f", true), call("x"+thoughtSignatureSeparator+"c2ln", "f", false)}},
			{Role: "user", Parts: []*Part{answer("x", "f", 0), answer("x"+thoughtSignatureSeparator+"c2ln", "f", 1)}},
		}, 2)
	})
	t.Run("a pre-strip joined id replayed without thoughtSignature keeps its signature on Gemini replay", func(t *testing.T) {
		msgs := convertGeminiContentsToResponsesMessages([]Content{
			{Role: "model", Parts: []*Part{call("a"+thoughtSignatureSeparator+"c2ln", "read_file", false)}},
			{Role: "user", Parts: []*Part{answer("a"+thoughtSignatureSeparator+"c2ln", "read_file", 0)}},
		})
		contents, _, err := convertResponsesMessagesToGeminiContents(msgs, "gemini-3-pro-preview", schemas.Gemini)
		require.NoError(t, err)
		var got *Part
		for _, c := range contents {
			for _, p := range c.Parts {
				if p.FunctionCall != nil {
					got = p
				}
			}
		}
		require.NotNil(t, got)
		assert.Equal(t, "a", got.FunctionCall.ID)
		assert.Equal(t, sig, []byte(got.ThoughtSignature))
	})
	t.Run("an explicit id with spaces is kept verbatim, so it cannot collide with a fallback", func(t *testing.T) {
		resp := &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			call("", "read_file", false), call(" read_file ", "read_file", false)}}}}}
		calls := genaiFunctionCallParts(ToGeminiResponsesResponse(resp.ToResponsesBifrostResponsesResponse()))
		require.Len(t, calls, 2)
		assert.NotEqual(t, calls[0].FunctionCall.ID, calls[1].FunctionCall.ID)
		assert.Equal(t, " read_file ", calls[1].FunctionCall.ID)
	})
	t.Run("a call's own id wins over another call's joined alias, in both orders", func(t *testing.T) {
		for _, reverse := range []bool{false, true} {
			answers := []*Part{answer("x", "read", 0), answer("x"+thoughtSignatureSeparator+"c2ln", "list", 1)}
			if reverse {
				slices.Reverse(answers)
			}
			pairs(t, []Content{{Role: "model", Parts: []*Part{call("x", "read", true), call("x"+thoughtSignatureSeparator+"c2ln", "list", false)}}, {Role: "user", Parts: answers}}, 2)
		}
	})
}

func TestConvertGeminiContentsToResponsesMessages_MintsUniqueCallIDsWhenMissing(t *testing.T) {
	fc := func(name, id, path string) *Part {
		return &Part{FunctionCall: &FunctionCall{ID: id, Name: name, Args: json.RawMessage(`{"Path":"` + path + `"}`)}}
	}
	fr := func(name, id, out string) *Part {
		return &Part{FunctionResponse: &FunctionResponse{ID: id, Name: name, Response: json.RawMessage(`{"output":"` + out + `"}`)}}
	}
	type pair struct{ callID, args, output string }
	collect := func(msgs []schemas.ResponsesMessage) (calls map[string]string, outputs []pair) {
		calls = map[string]string{}
		for _, m := range msgs {
			switch *m.Type {
			case schemas.ResponsesMessageTypeFunctionCall:
				_, dup := calls[*m.ResponsesToolMessage.CallID]
				require.False(t, dup, "duplicate call_id %q", *m.ResponsesToolMessage.CallID)
				calls[*m.ResponsesToolMessage.CallID] = *m.ResponsesToolMessage.Arguments
			case schemas.ResponsesMessageTypeFunctionCallOutput:
				id := *m.ResponsesToolMessage.CallID
				outputs = append(outputs, pair{id, calls[id], *m.ResponsesToolMessage.Output.ResponsesToolCallOutputStr})
			}
		}
		return calls, outputs
	}

	tests := []struct {
		name     string
		contents []Content
		want     []pair // callID left empty: only args→output pairing is asserted
		wantIDs  []string
	}{
		{
			name: "same-name parallel calls without ids",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "", "a.txt"), fc("read_file", "", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "AAA"), fr("read_file", "", "BBB")}},
			},
			want: []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
		},
		{
			name: "interleaved names pair per name in order",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "", "a.txt"), fc("list_dir", "", "."), fc("read_file", "", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("list_dir", "", "LS"), fr("read_file", "", "AAA"), fr("read_file", "", "BBB")}},
			},
			want: []pair{{args: `{"Path":"."}`, output: "LS"}, {args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
		},
		{
			name: "ids stay unique across turns",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "", "a.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "AAA")}},
				{Role: "model", Parts: []*Part{fc("read_file", "", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "BBB")}},
			},
			want: []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
		},
		{
			name: "a signed call's joined id is not inherited by a later unsigned call with the same id",
			contents: []Content{
				{Role: "model", Parts: []*Part{{FunctionCall: &FunctionCall{ID: "read_file", Name: "read_file", Args: json.RawMessage(`{"Path":"a.txt"}`)}, ThoughtSignature: []byte("sig")}}},
				{Role: "user", Parts: []*Part{fr("read_file", "read_file", "AAA")}},
				{Role: "model", Parts: []*Part{fc("read_file", "read_file", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "read_file", "BBB")}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
			wantIDs: []string{"read_file" + thoughtSignatureSeparator + "c2ln", "read_file_2"}, // no two calls share a base
		},
		{
			name: "a joined-id echo also releases the signed call's id for a later unsigned call",
			contents: []Content{
				{Role: "model", Parts: []*Part{{FunctionCall: &FunctionCall{ID: "read_file", Name: "read_file", Args: json.RawMessage(`{"Path":"a.txt"}`)}, ThoughtSignature: []byte("sig")}}},
				{Role: "user", Parts: []*Part{fr("read_file", "read_file"+thoughtSignatureSeparator+"c2ln", "AAA")}},
				{Role: "model", Parts: []*Part{fc("read_file", "read_file", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "read_file", "BBB")}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
			wantIDs: []string{"read_file" + thoughtSignatureSeparator + "c2ln", "read_file_2"}, // no two calls share a base
		},
		{
			name: "an id-less response also releases the signed call's id for a later unsigned call",
			contents: []Content{
				{Role: "model", Parts: []*Part{{FunctionCall: &FunctionCall{ID: "read_file", Name: "read_file", Args: json.RawMessage(`{"Path":"a.txt"}`)}, ThoughtSignature: []byte("sig")}}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "AAA")}},
				{Role: "model", Parts: []*Part{fc("read_file", "read_file", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "read_file", "BBB")}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
			wantIDs: []string{"read_file" + thoughtSignatureSeparator + "c2ln", "read_file_2"}, // no two calls share a base
		},
		{
			name: "same-turn signed and unsigned calls sharing an id each get their own response",
			contents: []Content{
				{Role: "model", Parts: []*Part{{FunctionCall: &FunctionCall{ID: "read_file", Name: "read_file", Args: json.RawMessage(`{"Path":"a.txt"}`)}, ThoughtSignature: []byte("sig")}, fc("read_file", "read_file_2", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "read_file", "AAA"), fr("read_file", "read_file_2", "BBB")}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
			wantIDs: []string{"read_file" + thoughtSignatureSeparator + "c2ln", "read_file_2"},
		},
		{
			name: "minted signed id skips the base of a supplied joined id",
			contents: []Content{
				{Role: "model", Parts: []*Part{
					fc("read_file", "bf_call_1"+thoughtSignatureSeparator+"c2ln", "a.txt"),
					{FunctionCall: &FunctionCall{Name: "read_file", Args: json.RawMessage(`{"Path":"b.txt"}`)}, ThoughtSignature: []byte("sig")},
				}},
				{Role: "user", Parts: []*Part{fr("read_file", "bf_call_1"+thoughtSignatureSeparator+"c2ln", "AAA"), fr("read_file", "", "BBB")}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
			wantIDs: []string{"bf_call_1" + thoughtSignatureSeparator + "c2ln", "bf_call_2" + thoughtSignatureSeparator + "c2ln"},
		},
		{
			name: "client ids are kept verbatim",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "c1", "a.txt"), fc("read_file", "c2", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "c2", "BBB"), fr("read_file", "c1", "AAA")}},
			},
			want:    []pair{{args: `{"Path":"b.txt"}`, output: "BBB"}, {args: `{"Path":"a.txt"}`, output: "AAA"}},
			wantIDs: []string{"c2", "c1"},
		},
		{
			name: "response without id pairs with a client-id call of the same name",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "c1", "a.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "AAA")}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}},
			wantIDs: []string{"c1"},
		},
		{
			name: "minted id skips a client-supplied bf_call_1 that comes first",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "bf_call_1", "a.txt"), fc("read_file", "", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "bf_call_1", "AAA"), fr("read_file", "", "BBB")}},
			},
			want: []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
		},
		{
			name: "minted id skips a client-supplied bf_call_1 that comes later",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "", "a.txt"), fc("read_file", "bf_call_1", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "AAA"), fr("read_file", "bf_call_1", "BBB")}},
			},
			want: []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
		},
		{
			name: "mixed supplied and missing call ids pair id-less responses in call order",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "c1", "a.txt"), fc("read_file", "", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "AAA"), fr("read_file", "", "BBB")}},
			},
			want: []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
		},
		{
			name: "supplied same-name call ids pair id-less responses in call order",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "c1", "a.txt"), fc("read_file", "c2", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "AAA"), fr("read_file", "", "BBB")}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
			wantIDs: []string{"c1", "c2"},
		},
		{
			name: "explicitly answered call leaves the queue for the id-less response",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "c1", "a.txt"), fc("read_file", "", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "c1", "AAA"), fr("read_file", "", "BBB")}},
			},
			want: []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"b.txt"}`, output: "BBB"}},
		},
		{
			name: "id-less response before an explicit one skips the explicitly answered call",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "c1", "a.txt"), fc("read_file", "c2", "b.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "BBB"), fr("read_file", "c1", "AAA")}},
			},
			want:    []pair{{args: `{"Path":"b.txt"}`, output: "BBB"}, {args: `{"Path":"a.txt"}`, output: "AAA"}},
			wantIDs: []string{"c2", "c1"},
		},
		{
			name: "continuing id-less response keeps the call for the next response",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "", "a.txt")}},
				{Role: "user", Parts: []*Part{
					{FunctionResponse: &FunctionResponse{Name: "read_file", WillContinue: schemas.Ptr(true), Response: json.RawMessage(`{"output":"PART1"}`)}},
					fr("read_file", "", "PART2"),
				}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "PART1"}, {args: `{"Path":"a.txt"}`, output: "PART2"}},
			wantIDs: []string{"bf_call_1", "bf_call_1"},
		},
		{
			name: "extra id-less response falls back to the last call of that name",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "c1", "a.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "", "AAA"), fr("read_file", "", "MORE")}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"a.txt"}`, output: "MORE"}},
			wantIDs: []string{"c1", "c1"},
		},
		{
			name: "id-less response after an explicit answer falls back to that call",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "c1", "a.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "c1", "AAA"), fr("read_file", "", "MORE")}},
			},
			want:    []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"a.txt"}`, output: "MORE"}},
			wantIDs: []string{"c1", "c1"},
		},
		{
			name: "supplied bf_call_1 on another function does not collide with a minted id",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("read_file", "bf_call_1", "a.txt"), fc("list_dir", "", ".")}},
				{Role: "user", Parts: []*Part{fr("read_file", "bf_call_1", "AAA"), fr("list_dir", "", "LS")}},
			},
			want: []pair{{args: `{"Path":"a.txt"}`, output: "AAA"}, {args: `{"Path":"."}`, output: "LS"}},
		},
		{
			name: "supplied bf_call_1 on a later turn does not collide with a minted id",
			contents: []Content{
				{Role: "model", Parts: []*Part{fc("list_dir", "", ".")}},
				{Role: "user", Parts: []*Part{fr("list_dir", "", "LS")}},
				{Role: "model", Parts: []*Part{fc("read_file", "bf_call_1", "a.txt")}},
				{Role: "user", Parts: []*Part{fr("read_file", "bf_call_1", "AAA")}},
			},
			want: []pair{{args: `{"Path":"."}`, output: "LS"}, {args: `{"Path":"a.txt"}`, output: "AAA"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msgs := convertGeminiContentsToResponsesMessages(tt.contents)
			_, outputs := collect(msgs)
			require.Len(t, outputs, len(tt.want))
			for i, w := range tt.want {
				assert.Equal(t, w.args, outputs[i].args, "output %d paired with wrong call", i)
				assert.Equal(t, w.output, outputs[i].output)
				if tt.wantIDs != nil {
					assert.Equal(t, tt.wantIDs[i], outputs[i].callID)
				}
			}
			// Deterministic so the prompt bytes (and provider prompt caches) are stable across turns.
			assert.Equal(t, msgs, convertGeminiContentsToResponsesMessages(tt.contents))

			// Round trip to Gemini keeps the declared function name on the response.
			contents, _, err := convertResponsesMessagesToGeminiContents(msgs, "gemini-2.5-pro", schemas.Gemini)
			require.NoError(t, err)
			for _, c := range contents {
				for _, p := range c.Parts {
					if p.FunctionResponse != nil {
						assert.Contains(t, []string{"read_file", "list_dir"}, p.FunctionResponse.Name)
					}
				}
			}
		})
	}
}

func BenchmarkConvertGeminiContentsToResponsesMessages_FunctionCalls(b *testing.B) {
	build := func(withIDs bool) []Content {
		id := func(n string) string {
			if withIDs {
				return n
			}
			return ""
		}
		return []Content{
			{Role: "user", Parts: []*Part{{Text: "read both files"}}},
			{Role: "model", Parts: []*Part{
				{FunctionCall: &FunctionCall{ID: id("c1"), Name: "read_file", Args: json.RawMessage(`{"Path":"a.txt"}`)}},
				{FunctionCall: &FunctionCall{ID: id("c2"), Name: "read_file", Args: json.RawMessage(`{"Path":"b.txt"}`)}},
			}},
			{Role: "user", Parts: []*Part{
				{FunctionResponse: &FunctionResponse{ID: id("c1"), Name: "read_file", Response: json.RawMessage(`{"output":"A"}`)}},
				{FunctionResponse: &FunctionResponse{ID: id("c2"), Name: "read_file", Response: json.RawMessage(`{"output":"B"}`)}},
			}},
		}
	}
	for _, tc := range []struct {
		name    string
		withIDs bool
	}{{"with_ids", true}, {"without_ids", false}} {
		contents := build(tc.withIDs)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = convertGeminiContentsToResponsesMessages(contents)
			}
		})
	}
}

func TestMalformedOutputFailsResponsesStream(t *testing.T) {
	t.Run("BeforeAnyOutputReturnsError", func(t *testing.T) {
		var response GenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(malformedResponseBody), &response))

		state := AcquireGeminiResponsesStreamState()
		t.Cleanup(func() { ReleaseGeminiResponsesStreamState(state) })

		events, err := response.ToBifrostResponsesStream(0, state)
		require.NotNil(t, err)
		assert.Empty(t, events)
		assert.Equal(t, 502, *err.StatusCode)
	})

	// The retry loop commits a stream on its first successful chunk. A first chunk
	// carrying only metadata must not emit response.created / response.in_progress on
	// its own, or the malformed chunk after it could not be retried.
	t.Run("AfterLifecycleOnlyChunkReturnsError", func(t *testing.T) {
		state := AcquireGeminiResponsesStreamState()
		t.Cleanup(func() { ReleaseGeminiResponsesStreamState(state) })

		var first GenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(
			`{"candidates":[{"content":{"role":"model"}}],"modelVersion":"gemini-3.1-pro-preview","responseId":"HzkEa9eBCNyRvfIPuK6LKA"}`,
		), &first))
		events, err := first.ToBifrostResponsesStream(0, state)
		require.Nil(t, err)
		assert.Empty(t, events, "lifecycle events alone must not commit the stream")

		var last GenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(malformedResponseBody), &last))
		events, err = last.ToBifrostResponsesStream(0, state)
		require.NotNil(t, err)
		assert.Empty(t, events)
		assert.Equal(t, 502, *err.StatusCode)
	})

	t.Run("LifecycleEventsLeadFirstOutputChunk", func(t *testing.T) {
		state := AcquireGeminiResponsesStreamState()
		t.Cleanup(func() { ReleaseGeminiResponsesStreamState(state) })

		var first GenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(
			`{"candidates":[{"content":{"role":"model"}}],"modelVersion":"gemini-3.1-pro-preview"}`,
		), &first))
		events, err := first.ToBifrostResponsesStream(0, state)
		require.Nil(t, err)
		require.Empty(t, events)

		var second GenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"Checking the weather"}]}}],"modelVersion":"gemini-3.1-pro-preview"}`,
		), &second))
		events, err = second.ToBifrostResponsesStream(0, state)
		require.Nil(t, err)
		require.GreaterOrEqual(t, len(events), 3)
		assert.Equal(t, schemas.ResponsesStreamResponseTypeCreated, events[0].Type)
		assert.Equal(t, 0, events[0].SequenceNumber)
		assert.Equal(t, schemas.ResponsesStreamResponseTypeInProgress, events[1].Type)
		assert.Equal(t, 1, events[1].SequenceNumber)
	})

	t.Run("AfterOutputClosesNormally", func(t *testing.T) {
		state := AcquireGeminiResponsesStreamState()
		t.Cleanup(func() { ReleaseGeminiResponsesStreamState(state) })

		var first GenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"Checking the weather"}]}}],"modelVersion":"gemini-3.1-pro-preview"}`,
		), &first))
		events, err := first.ToBifrostResponsesStream(0, state)
		require.Nil(t, err)
		require.NotEmpty(t, events)

		var last GenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(malformedResponseBody), &last))
		events, err = last.ToBifrostResponsesStream(len(events), state)
		assert.Nil(t, err, "text already reached the client, so the stream must close rather than fail")
		assert.NotEmpty(t, events)
	})
}

func TestResolveResponsesAudioURLsEmptyDownloadIsBadRequest(t *testing.T) {
	fetches := stubAudioFetchBytes(t, nil)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := ResolveResponsesAudioURLs(ctx, responsesAudioURLRequest("https://audio.example/empty.wav"))
	require.Error(t, err)
	require.True(t, providerUtils.IsInvalidRequestError(err), "want a 400-class error, got %v", err)
	require.Contains(t, err.Error(), "input[0].content[0]")
	require.NotErrorIs(t, err, errUnresolvedAudioURL)
	require.Equal(t, int32(1), fetches.Load())
}

func TestConvertResponsesMessagesToGeminiContents_RolelessItemsGetRole(t *testing.T) {
	messages := []schemas.ResponsesMessage{
		{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("spawn a subagent")},
		},
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr("call_1"),
				Name:      schemas.Ptr("spawn_agent"),
				Arguments: schemas.Ptr(`{}`),
			},
		},
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("call_1"),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("agent started")},
			},
		},
		{
			Type: schemas.Ptr(schemas.ResponsesMessageType("agent_message")),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("found 3 TODOs")},
			}},
		},
	}

	contents, _, err := convertResponsesMessagesToGeminiContents(messages, "gemini-2.5-pro", schemas.Vertex)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantRoles := []string{"user", "model", "user", "user"}
	if len(contents) != len(wantRoles) {
		t.Fatalf("got %d contents, want %d", len(contents), len(wantRoles))
	}
	for i, c := range contents {
		if c.Role != wantRoles[i] {
			t.Errorf("contents[%d].Role = %q, want %q", i, c.Role, wantRoles[i])
		}
	}
	if got := contents[3].Parts[0].Text; got != "found 3 TODOs" {
		t.Errorf("agent_message text = %q, want %q", got, "found 3 TODOs")
	}
}

const vertexRecursiveToolParameters = `{"type":"object","required":["filter"],"properties":{"filter":{"$ref":"#/$defs/Filter"}},"$defs":{"Filter":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/Filter"}}]}}}`

func TestVertexResponsesRecursiveToolParameters(t *testing.T) {
	for _, provider := range []schemas.ModelProvider{schemas.Vertex, schemas.Gemini} {
		t.Run(string(provider), func(t *testing.T) {
			var params schemas.ResponsesParameters
			require.NoError(t, schemas.Unmarshal([]byte(`{"tools":[{"type":"function","name":"search_records","parameters":`+vertexRecursiveToolParameters+`}]}`), &params))
			req := &schemas.BifrostResponsesRequest{Provider: provider, Model: "gemini-4-carbon", Params: &params}
			out, err := ToGeminiResponsesRequest(nil, req)
			require.NoError(t, err)
			wire := out.Tools[0].FunctionDeclarations[0].ParametersJSONSchema.(json.RawMessage)
			assert.NotContains(t, string(wire), `"$ref"`)
			assert.JSONEq(t, `["filter"]`, gjson.GetBytes(wire, "required").Raw)
			assert.Equal(t, "string", gjson.GetBytes(wire, "properties.filter.anyOf.1.additionalProperties.anyOf.0.type").String())
			original, err := providerUtils.MarshalSorted(params.Tools[0].ResponsesToolFunction.Parameters)
			require.NoError(t, err)
			assert.JSONEq(t, vertexRecursiveToolParameters, string(original))
		})
	}
}

func BenchmarkVertexResponsesToolParameters(b *testing.B) {
	for _, tc := range []struct{ name, schema string }{
		{"plain", `{"type":"object","properties":{"filter":{"type":"string"}}}`},
		{"recursive", vertexRecursiveToolParameters},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var params schemas.ResponsesParameters
			require.NoError(b, schemas.Unmarshal([]byte(`{"tools":[{"type":"function","name":"search_records","parameters":`+tc.schema+`}]}`), &params))
			req := &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: "gemini-4-carbon", Params: &params}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ToGeminiResponsesRequest(nil, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Gemini 3 histories sign their calls, so they take the pairer's remap path.
func BenchmarkConvertGeminiContentsToResponsesMessages_SignedFunctionCalls(b *testing.B) {
	contents := []Content{
		{Role: "user", Parts: []*Part{{Text: "read both files"}}},
		{Role: "model", Parts: []*Part{
			{FunctionCall: &FunctionCall{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"Path":"a.txt"}`)}, ThoughtSignature: bytes.Repeat([]byte{0x5a}, 400)},
			{FunctionCall: &FunctionCall{ID: "c2", Name: "read_file", Args: json.RawMessage(`{"Path":"b.txt"}`)}},
		}},
		{Role: "user", Parts: []*Part{
			{FunctionResponse: &FunctionResponse{ID: "c1", Name: "read_file", Response: json.RawMessage(`{"output":"A"}`)}},
			{FunctionResponse: &FunctionResponse{ID: "c2", Name: "read_file", Response: json.RawMessage(`{"output":"B"}`)}},
		}},
	}
	b.ReportAllocs()
	for b.Loop() {
		convertGeminiContentsToResponsesMessages(contents)
	}
}

// TestConvertContentBlockToGeminiPart_FlatInputAudio pins that the flat audio_url input_audio
// shape reaches Gemini as inline data, the same way the nested object does.
func TestConvertContentBlockToGeminiPart_FlatInputAudio(t *testing.T) {
	part, err := convertContentBlockToGeminiPart(schemas.ResponsesMessageContentBlock{
		Type:     schemas.ResponsesInputMessageContentBlockTypeAudio,
		AudioURL: schemas.Ptr("data:audio/wav;base64,UklGRg=="),
	})
	require.NoError(t, err)
	require.NotNil(t, part)
	require.NotNil(t, part.InlineData)
	assert.Equal(t, "audio/wav", part.InlineData.MIMEType)
	assert.Equal(t, "UklGRg==", part.InlineData.Data)

	// Raw PCM has no rate in a Gemini blob, so it gets no part, as a file_id-only block does.
	part, err = convertContentBlockToGeminiPart(schemas.ResponsesMessageContentBlock{
		Type:        schemas.ResponsesInputMessageContentBlockTypeAudio,
		AudioURL:    schemas.Ptr("data:audio/pcm;base64,AAAA"),
		AudioFormat: &schemas.ResponsesInputAudioFormat{Type: "audio/pcm", SampleRate: schemas.Ptr(24000)},
	})
	require.NoError(t, err)
	assert.Nil(t, part, "raw pcm must not reach Gemini as inline audio without its sample rate")
}

func TestFunctionOutputContentAudioURLNeverFetched(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer server.Close()
	stubAudioFetch(t, func(_ context.Context, url string, _ int) (string, string, error) {
		resp, err := server.Client().Get(url)
		if err == nil {
			resp.Body.Close()
		}
		return "audio/wav", "QUJD", err
	})
	request := responsesAudioURLRequest(server.URL)
	request.Input[0].Type = schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput)
	request.Input[0].ResponsesToolMessage = &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call")}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, resolve := range []func(*schemas.BifrostContext, *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesRequest, error){ResolveResponsesAudioURLs, resolveInteractionsAudioURLs} {
		resolved, err := resolve(ctx, request)
		require.NoError(t, err)
		require.Zero(t, requests.Load())
		require.Same(t, request, resolved)
	}
}
