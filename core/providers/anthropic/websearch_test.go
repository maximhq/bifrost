package anthropic

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestWebSearch_OutputItemAdded_StoresID verifies that a WebSearch function_call
// output_item.added event stores the item ID in the per-request stream state so that
// subsequent argument deltas can be skipped.
func TestWebSearch_OutputItemAdded_StoresID(t *testing.T) {
	t.Parallel()

	const itemID = "toolu_ws_storesid_test"

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	bifrostResp := &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
		OutputIndex: schemas.Ptr(0),
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr(itemID),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr(itemID),
				Name:      schemas.Ptr("WebSearch"),
				Arguments: schemas.Ptr(""),
			},
		},
	}

	events := ToAnthropicResponsesStreamResponse(ctx, bifrostResp)

	// Should emit content_block_start
	if len(events) == 0 {
		t.Fatal("expected at least one event")
	}
	if events[0].Type != AnthropicStreamEventTypeContentBlockStart {
		t.Errorf("event[0].Type = %v, want content_block_start", events[0].Type)
	}
	if events[0].ContentBlock == nil || events[0].ContentBlock.Input == nil {
		t.Fatal("expected ContentBlock with Input")
	}
	if string(events[0].ContentBlock.Input) != "{}" {
		t.Errorf("ContentBlock.Input = %s, want {}", events[0].ContentBlock.Input)
	}

	// ID must now be tracked in per-request state
	state := getOrCreateAnthropicToResponsesStreamState(ctx)
	if !state.webSearchItemIDs[itemID] {
		t.Error("expected item ID to be stored in per-request stream state after output_item.added")
	}
}

// TestWebSearch_FunctionCallArgumentsDelta_Skipped verifies that argument deltas
// for a tracked WebSearch item are skipped (returning nil) regardless of the
// user agent — the fix for the original bug where non-Claude Code clients lost
// the query.
func TestWebSearch_FunctionCallArgumentsDelta_Skipped(t *testing.T) {
	t.Parallel()

	const itemID = "toolu_ws_skip_test"

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	// Pre-seed per-request state as if output_item.added already fired
	state := getOrCreateAnthropicToResponsesStreamState(ctx)
	state.webSearchItemIDs = map[string]bool{itemID: true}

	partial := `{"query": "world news"`
	bifrostResp := &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
		OutputIndex: new(0),
		ItemID:      new(itemID),
		Delta:       &partial,
	}

	events := ToAnthropicResponsesStreamResponse(ctx, bifrostResp)

	if len(events) != 0 {
		t.Errorf("expected deltas to be skipped (0 events), got %d", len(events))
	}
}

// TestWebSearch_OutputItemDone_GeneratesSyntheticDeltas verifies that when
// output_item.done fires for a tracked WebSearch item, synthetic input_json_delta
// events carrying the full query are emitted, followed by content_block_stop.
// This applies for ALL clients regardless of user agent.
func TestWebSearch_OutputItemDone_GeneratesSyntheticDeltas(t *testing.T) {
	t.Parallel()

	const itemID = "toolu_ws_synth_test"

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	// Pre-seed per-request state as if output_item.added already fired
	state := getOrCreateAnthropicToResponsesStreamState(ctx)
	state.webSearchItemIDs = map[string]bool{itemID: true}

	query := `{"query":"world news today"}`
	bifrostResp := &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
		OutputIndex: schemas.Ptr(1),
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr(itemID),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr(itemID),
				Name:      schemas.Ptr("WebSearch"),
				Arguments: &query,
			},
		},
	}

	events := ToAnthropicResponsesStreamResponse(ctx, bifrostResp)

	// Must have at least one input_json_delta and a final content_block_stop
	if len(events) < 2 {
		t.Fatalf("expected at least 2 events (deltas + stop), got %d", len(events))
	}

	// All events except last must be input_json_delta
	for i, ev := range events[:len(events)-1] {
		if ev.Type != AnthropicStreamEventTypeContentBlockDelta {
			t.Errorf("event[%d].Type = %v, want content_block_delta", i, ev.Type)
			continue
		}
		if ev.Delta == nil || ev.Delta.Type != AnthropicStreamDeltaTypeInputJSON {
			t.Errorf("event[%d].Delta.Type = %v, want input_json", i, ev.Delta)
		}
	}

	// Last event must be content_block_stop
	last := events[len(events)-1]
	if last.Type != AnthropicStreamEventTypeContentBlockStop {
		t.Errorf("last event.Type = %v, want content_block_stop", last.Type)
	}

	// Reconstruct the accumulated JSON from the deltas
	var accumulated string
	for _, ev := range events[:len(events)-1] {
		if ev.Delta != nil && ev.Delta.PartialJSON != nil {
			accumulated += *ev.Delta.PartialJSON
		}
	}
	var got map[string]interface{}
	if err := json.Unmarshal([]byte(accumulated), &got); err != nil {
		t.Fatalf("accumulated JSON invalid: %v — got %q", err, accumulated)
	}
	if got["query"] != "world news today" {
		t.Errorf("query = %v, want %q", got["query"], "world news today")
	}

	// ID must have been cleaned up from per-request state
	if state.webSearchItemIDs[itemID] {
		t.Error("expected item ID to be removed from per-request stream state after output_item.done")
	}
}

// TestWebSearch_FullFlow_AnyUserAgent is the regression test for the original bug.
// It simulates the complete streaming sequence:
//
//	output_item.added → FunctionCallArgumentsDelta (×N) → output_item.done
//
// and verifies that the client-facing Anthropic stream contains proper
// input_json_delta events with the query, regardless of user agent.
func TestWebSearch_FullFlow_AnyUserAgent(t *testing.T) {
	t.Parallel()

	const itemID = "toolu_ws_fullflow_test"

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	var allEvents []*AnthropicStreamEvent

	// Step 1: output_item.added
	addedResp := &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
		OutputIndex: schemas.Ptr(0),
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr(itemID),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr(itemID),
				Name:      schemas.Ptr("WebSearch"),
				Arguments: schemas.Ptr(""),
			},
		},
	}
	allEvents = append(allEvents, ToAnthropicResponsesStreamResponse(ctx, addedResp)...)

	// Step 2: FunctionCallArgumentsDelta events (should be skipped)
	for _, partial := range []string{`{"query": "`, `latest AI`, `news"}`} {
		p := partial
		deltaResp := &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
			OutputIndex: schemas.Ptr(0),
			ItemID:      schemas.Ptr(itemID),
			Delta:       &p,
		}
		allEvents = append(allEvents, ToAnthropicResponsesStreamResponse(ctx, deltaResp)...)
	}

	// Step 3: output_item.done with full accumulated arguments
	fullArgs := `{"query":"latest AI news"}`
	doneResp := &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
		OutputIndex: schemas.Ptr(0),
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr(itemID),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr(itemID),
				Name:      schemas.Ptr("WebSearch"),
				Arguments: &fullArgs,
			},
		},
	}
	allEvents = append(allEvents, ToAnthropicResponsesStreamResponse(ctx, doneResp)...)

	// Verify the sequence:
	// [0] content_block_start (input:{})
	// [1..N-1] input_json_delta events
	// [N] content_block_stop
	if len(allEvents) < 3 {
		t.Fatalf("expected at least 3 events, got %d: %v", len(allEvents), allEvents)
	}

	// First event: content_block_start with empty input
	if allEvents[0].Type != AnthropicStreamEventTypeContentBlockStart {
		t.Errorf("allEvents[0].Type = %v, want content_block_start", allEvents[0].Type)
	}

	// Last event: content_block_stop
	last := allEvents[len(allEvents)-1]
	if last.Type != AnthropicStreamEventTypeContentBlockStop {
		t.Errorf("last event.Type = %v, want content_block_stop", last.Type)
	}

	// Middle events: all input_json_delta
	for i, ev := range allEvents[1 : len(allEvents)-1] {
		if ev.Type != AnthropicStreamEventTypeContentBlockDelta {
			t.Errorf("allEvents[%d].Type = %v, want content_block_delta", i+1, ev.Type)
		}
		if ev.Delta == nil || ev.Delta.Type != AnthropicStreamDeltaTypeInputJSON {
			t.Errorf("allEvents[%d].Delta.Type = %v, want input_json", i+1, ev.Delta)
		}
	}

	// Reconstruct query from synthetic deltas
	var accumulated string
	for _, ev := range allEvents[1 : len(allEvents)-1] {
		if ev.Delta != nil && ev.Delta.PartialJSON != nil {
			accumulated += *ev.Delta.PartialJSON
		}
	}
	var got map[string]interface{}
	if err := json.Unmarshal([]byte(accumulated), &got); err != nil {
		t.Fatalf("reconstructed JSON is invalid: %v — got %q", err, accumulated)
	}
	if got["query"] != "latest AI news" {
		t.Errorf("reconstructed query = %v, want %q", got["query"], "latest AI news")
	}
}

// TestServerSearchTools_VersionRecognition guards the request converter against a
// newer version-dated web_search / web_fetch tool type being silently downgraded to
// a client function tool. convertAnthropicToolToBifrost matches these by prefix
// (mirroring the unmarshaler and the chat path), so any current or future dated
// version must map to the neutral server-tool type. Anti-vacuous: the future-dated
// entries (…20260318) fall through to ResponsesToolTypeFunction before the fix.
func TestServerSearchTools_VersionRecognition(t *testing.T) {
	t.Parallel()
	cases := []struct {
		toolType string
		want     schemas.ResponsesToolType
	}{
		// web_search: known versions + a future-dated one.
		{"web_search_20250305", schemas.ResponsesToolTypeWebSearch},
		{"web_search_20260209", schemas.ResponsesToolTypeWebSearch},
		{"web_search_20260318", schemas.ResponsesToolTypeWebSearch},
		// web_fetch: known versions + the reported 20260318.
		{"web_fetch_20250910", schemas.ResponsesToolTypeWebFetch},
		{"web_fetch_20260209", schemas.ResponsesToolTypeWebFetch},
		{"web_fetch_20260309", schemas.ResponsesToolTypeWebFetch},
		{"web_fetch_20260318", schemas.ResponsesToolTypeWebFetch},
	}
	for _, c := range cases {
		t.Run(c.toolType, func(t *testing.T) {
			in := &AnthropicTool{Type: schemas.Ptr(AnthropicToolType(c.toolType)), Name: "web_fetch"}
			neutral := convertAnthropicToolToBifrost(in)
			if neutral == nil {
				t.Fatalf("%s: convertAnthropicToolToBifrost returned nil", c.toolType)
			}
			if neutral.Type != c.want {
				t.Errorf("%s: neutral tool type = %q, want %q (must not fall through to a client function tool)", c.toolType, neutral.Type, c.want)
			}
		})
	}
}

// webSearchTurnBody is an /anthropic/v1/messages request whose last assistant turn is
// the given content, followed by followUp (a user message, or "" for none).
func webSearchTurnBody(model, assistantContent, followUp string) string {
	if followUp != "" {
		followUp = "," + followUp
	}
	return `{"model":"` + model + `","max_tokens":1024,
"tools":[{"type":"web_search_20250305","name":"web_search"},
{"name":"kubectl","input_schema":{"type":"object","properties":{"args":{"type":"string"}}}}],
"messages":[{"role":"user","content":"why are pods crashing?"},
{"role":"assistant","content":` + assistantContent + `}` + followUp + `]}`
}

// webSearchRequestRoundTrip sends body through the /anthropic/v1/messages request path
// (Anthropic wire -> neutral -> Anthropic wire) and returns the neutral input and the
// rebuilt assistant turn.
func webSearchRequestRoundTrip(t *testing.T, body string) ([]schemas.ResponsesMessage, []AnthropicContentBlock) {
	t.Helper()
	var req AnthropicMessageRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	neutral := req.ToBifrostResponsesRequest(ctx)
	out, err := ToAnthropicResponsesRequest(ctx, neutral)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	return neutral.Input, webSearchAssistantBlocks(out.Messages)
}

// webSearchAssistantBlocks returns the assistant blocks of a rebuilt request in order.
// The converter may split one turn over consecutive assistant messages, which Anthropic
// reads as a single turn.
func webSearchAssistantBlocks(messages []AnthropicMessage) []AnthropicContentBlock {
	var blocks []AnthropicContentBlock
	for _, m := range messages {
		if m.Role == AnthropicMessageRoleAssistant {
			blocks = append(blocks, m.Content.ContentBlocks...)
		}
	}
	return blocks
}

func webSearchBlockTypes(blocks []AnthropicContentBlock) []string {
	types := make([]string, 0, len(blocks))
	for _, b := range blocks {
		types = append(types, string(b.Type))
	}
	return types
}

func webSearchCallStatus(t *testing.T, items []schemas.ResponsesMessage) string {
	t.Helper()
	for _, item := range items {
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeWebSearchCall {
			if item.Status == nil {
				return ""
			}
			return *item.Status
		}
	}
	t.Fatalf("no web_search_call among %d neutral items", len(items))
	return ""
}

// A web_search server_tool_use with no web_search_tool_result is a search Anthropic has
// not run yet: it defers a search called in the same turn as a client tool, and resumes
// it when the turn is sent back with the client tool_result blocks. The rebuilt request
// must keep that call bare. A synthesized result turns it into a finished search, the
// turn no longer ends on the client tool_use, and Anthropic rejects the request with
// "tool_use ids were found without tool_result blocks immediately after".
func TestWebSearch_PendingCallKeepsNoResultOnRequestRoundTrip(t *testing.T) {
	const (
		thinking   = `{"type":"thinking","thinking":"check the pods, then search","signature":"sig"}`
		clientUse  = `{"type":"tool_use","id":"toolu_01Qn","name":"kubectl","input":{"args":"get pods"}}`
		pendingUse = `{"type":"server_tool_use","id":"srvtoolu_01Js","name":"web_search","input":{"query":"pod crashloop"}}`
		clientDone = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01Qn","content":"CrashLoopBackOff"}]}`
	)
	cases := []struct {
		name      string
		assistant string
		followUp  string
		want      []string
	}{
		{"client tool before the search", "[" + thinking + "," + clientUse + "," + pendingUse + "]", clientDone,
			[]string{"thinking", "tool_use", "server_tool_use"}},
		{"search before the client tool", "[" + pendingUse + "," + clientUse + "]", clientDone,
			[]string{"server_tool_use", "tool_use"}},
		{"paused turn with no client tool", `[{"type":"text","text":"Searching."},` + pendingUse + "]", "",
			[]string{"text", "server_tool_use"}},
	}
	// Vertex and Azure send Claude through the same converters as the Anthropic host.
	for _, model := range []string{"claude-sonnet-4-6", "anthropic/claude-sonnet-4-6", "vertex/claude-sonnet-4-6", "azure/claude-sonnet-4-6"} {
		for _, tc := range cases {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				neutral, blocks := webSearchRequestRoundTrip(t, webSearchTurnBody(model, tc.assistant, tc.followUp))
				if got := webSearchCallStatus(t, neutral); got != "in_progress" {
					t.Errorf("neutral web_search_call status = %q, want in_progress", got)
				}
				got := webSearchBlockTypes(blocks)
				if strings.Join(got, ",") != strings.Join(tc.want, ",") {
					t.Fatalf("assistant turn = %v, want %v", got, tc.want)
				}
				for _, b := range blocks {
					if b.Type != AnthropicContentBlockTypeServerToolUse {
						continue
					}
					if b.ID == nil || *b.ID != "srvtoolu_01Js" {
						t.Errorf("server_tool_use id = %v, want srvtoolu_01Js", b.ID)
					}
					if string(b.Input) != `{"query":"pod crashloop"}` {
						t.Errorf("server_tool_use input = %s", b.Input)
					}
				}
			})
		}
	}
}

// interleavedSearchTurn is an assistant turn where the model thought, searched, thought,
// searched again, thought once more and then called a client tool, as Claude does with
// adaptive thinking and web_search declared together.
const interleavedSearchTurn = `[{"type":"thinking","thinking":"th0 search the advisory","signature":"sig0"},
{"type":"server_tool_use","id":"srvtoolu_01","name":"web_search","input":{"query":"VMSA-2025-0013"}},
{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01","content":[{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"enc"}]},
{"type":"thinking","thinking":"th3 search the fixed build","signature":"sig3"},
{"type":"server_tool_use","id":"srvtoolu_02","name":"web_search","input":{"query":"ESXi 8.0 U3f build"}},
{"type":"web_search_tool_result","tool_use_id":"srvtoolu_02","content":[{"type":"web_search_result","url":"https://example.com/b","title":"B","encrypted_content":"enc"}]},
{"type":"thinking","thinking":"th6 check the hosts","signature":"sig6"},
{"type":"tool_use","id":"toolu_01Qn","name":"kubectl","input":{"args":"get nodes"}}]`

const interleavedSearchFollowUp = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01Qn","content":"8 nodes Ready"}]}`

// A replayed turn with several searches leaves in the order the client sent it. A
// thinking block's signature binds to the content before it, so a turn rebuilt with its
// thinking moved ahead of an earlier search is rejected by Anthropic with "thinking
// blocks in the latest assistant message cannot be modified".
func TestWebSearch_InterleavedThinkingKeepsOrderOnRequestRoundTrip(t *testing.T) {
	want := "thinking:th0 search the advisory,server_tool_use,web_search_tool_result," +
		"thinking:th3 search the fixed build,server_tool_use,web_search_tool_result," +
		"thinking:th6 check the hosts,tool_use"
	for _, model := range []string{"claude-sonnet-4-6", "anthropic/claude-sonnet-4-6", "vertex/claude-sonnet-4-6", "azure/claude-sonnet-4-6"} {
		t.Run(model, func(t *testing.T) {
			_, blocks := webSearchRequestRoundTrip(t, webSearchTurnBody(model, interleavedSearchTurn, interleavedSearchFollowUp))
			if got := strings.Join(thinkingAwareBlockTypes(blocks), ","); got != want {
				t.Fatalf("assistant turn reordered on egress\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

// Mixing server tools in one turn keeps the same order: an agent that declares web_search
// and web_fetch together replays thinking A, search, thinking B, fetch, thinking C, tool_use.
const searchThenFetchTurn = `[{"type":"thinking","thinking":"th0 search first","signature":"sig0"},
{"type":"server_tool_use","id":"srvtoolu_01","name":"web_search","input":{"query":"VMSA-2025-0013"}},
{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01","content":[{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"enc"}]},
{"type":"thinking","thinking":"th3 fetch the advisory","signature":"sig3"},
{"type":"server_tool_use","id":"srvtoolu_02","name":"web_fetch","input":{"url":"https://example.com/a"}},
{"type":"web_fetch_tool_result","tool_use_id":"srvtoolu_02","content":{"type":"web_fetch_result","url":"https://example.com/a","retrieved_at":"2026-11-25T00:00:00Z","content":{"type":"document","title":"A","source":{"type":"text","media_type":"text/plain","data":"Full text content"}}}},
{"type":"thinking","thinking":"th6 check the hosts","signature":"sig6"},
{"type":"tool_use","id":"toolu_01Qn","name":"kubectl","input":{"args":"get nodes"}}]`

func TestWebSearch_InterleavedThinkingWithWebFetchKeepsOrderOnRequestRoundTrip(t *testing.T) {
	want := "thinking:th0 search first,server_tool_use,web_search_tool_result," +
		"thinking:th3 fetch the advisory,server_tool_use,web_fetch_tool_result," +
		"thinking:th6 check the hosts,tool_use"
	_, blocks := webSearchRequestRoundTrip(t, webSearchTurnBody("claude-sonnet-4-6", searchThenFetchTurn, interleavedSearchFollowUp))
	if got := strings.Join(thinkingAwareBlockTypes(blocks), ","); got != want {
		t.Fatalf("assistant turn reordered on egress\n got: %s\nwant: %s", got, want)
	}
}

// /v1/responses and the Go SDK enter at the neutral types, where the same egress rebuilds
// the Anthropic turn: reasoning items interleaved with web_search_call items must keep
// their positions too.
func TestWebSearch_InterleavedReasoningKeepsOrderFromNeutralInput(t *testing.T) {
	user := schemas.ResponsesInputMessageRoleUser
	reasoning := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{{Text: text}}}}
	}
	search := func(id, query string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{ID: schemas.Ptr(id), Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall), Status: schemas.Ptr("completed"),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{Action: &schemas.ResponsesToolMessageActionStruct{
				ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{Type: "search", Query: schemas.Ptr(query)}}}}
	}
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-6",
		Input: []schemas.ResponsesMessage{
			{Role: &user, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("which build fixes the advisory?")}},
			reasoning("th0 search first"), search("srvtoolu_01", "VMSA-2025-0013"),
			reasoning("th3 search the build"), search("srvtoolu_02", "ESXi 8.0 U3f build"),
			reasoning("th6 check the hosts"),
			{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall), Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("toolu_01Qn"), Name: schemas.Ptr("kubectl"), Arguments: schemas.Ptr(`{"args":"get nodes"}`)}},
			{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("toolu_01Qn"),
					Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("8 nodes Ready")}}},
		},
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	out, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	want := "thinking:th0 search first,server_tool_use,web_search_tool_result," +
		"thinking:th3 search the build,server_tool_use,web_search_tool_result," +
		"thinking:th6 check the hosts,tool_use"
	if got := strings.Join(thinkingAwareBlockTypes(webSearchAssistantBlocks(out.Messages)), ","); got != want {
		t.Fatalf("assistant turn reordered on egress\n got: %s\nwant: %s", got, want)
	}
}

// Every server-tool call type the egress turns into assistant blocks keeps the reasoning
// around it in place: thinking, call, thinking, call, thinking, client tool_use.
func TestWebSearch_InterleavedReasoningKeepsOrderForEveryServerToolCall(t *testing.T) {
	type callFn func(id string) schemas.ResponsesMessage
	item := func(typ schemas.ResponsesMessageType, id string, tm *schemas.ResponsesToolMessage) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{ID: schemas.Ptr(id), Type: schemas.Ptr(typ), Status: schemas.Ptr("completed"), ResponsesToolMessage: tm}
	}
	calls := map[string]callFn{
		"web_search_call": func(id string) schemas.ResponsesMessage {
			return item(schemas.ResponsesMessageTypeWebSearchCall, id, &schemas.ResponsesToolMessage{Action: &schemas.ResponsesToolMessageActionStruct{
				ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{Type: "search", Query: schemas.Ptr("q " + id)}}})
		},
		"web_fetch_call": func(id string) schemas.ResponsesMessage {
			return item(schemas.ResponsesMessageTypeWebFetchCall, id, &schemas.ResponsesToolMessage{CallID: schemas.Ptr(id)})
		},
		"code_interpreter_call": func(id string) schemas.ResponsesMessage {
			return item(schemas.ResponsesMessageTypeCodeInterpreterCall, id, &schemas.ResponsesToolMessage{CallID: schemas.Ptr(id),
				ResponsesCodeInterpreterToolCall: &schemas.ResponsesCodeInterpreterToolCall{Code: schemas.Ptr("print(1)")}})
		},
		"tool_search_call": func(id string) schemas.ResponsesMessage {
			return item(schemas.ResponsesMessageTypeToolSearchCall, id, &schemas.ResponsesToolMessage{CallID: schemas.Ptr(id), Arguments: schemas.Ptr(`{"query":"weather"}`)})
		},
		"advisor_call": func(id string) schemas.ResponsesMessage {
			return item(schemas.ResponsesMessageTypeAdvisorCall, id, &schemas.ResponsesToolMessage{CallID: schemas.Ptr(id)})
		},
		"mcp_call": func(id string) schemas.ResponsesMessage {
			return item(schemas.ResponsesMessageTypeMCPCall, id, &schemas.ResponsesToolMessage{Name: schemas.Ptr("lookup"), ServerLabel: schemas.Ptr("docs"), Arguments: schemas.Ptr(`{}`)})
		},
		"mcp_approval_request": func(id string) schemas.ResponsesMessage {
			return item(schemas.ResponsesMessageTypeMCPApprovalRequest, id, &schemas.ResponsesToolMessage{Name: schemas.Ptr("lookup"), ServerLabel: schemas.Ptr("docs"), Arguments: schemas.Ptr(`{}`)})
		},
		"computer_call": func(id string) schemas.ResponsesMessage {
			return item(schemas.ResponsesMessageTypeComputerCall, id, &schemas.ResponsesToolMessage{CallID: schemas.Ptr(id)})
		},
	}
	user := schemas.ResponsesInputMessageRoleUser
	reasoning := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{{Text: text}}}}
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Anthropic,
				Model:    "claude-sonnet-4-6",
				Input: []schemas.ResponsesMessage{
					{Role: &user, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("go")}},
					reasoning("A"), call("srvtoolu_01"),
					reasoning("B"), call("srvtoolu_02"),
					reasoning("C"),
					{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall), Status: schemas.Ptr("completed"),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("toolu_01Qn"), Name: schemas.Ptr("kubectl"), Arguments: schemas.Ptr(`{"args":"get nodes"}`)}},
				},
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			out, err := ToAnthropicResponsesRequest(ctx, req)
			if err != nil {
				t.Fatalf("ToAnthropicResponsesRequest: %v", err)
			}
			// Collapse the turn to thinking markers and call ids: a call's blocks (its use and
			// its result) share one id, so A, B and C must each sit between the calls they were
			// produced around, the two calls must keep their order, and the client tool_use
			// must close the turn.
			blocks := webSearchAssistantBlocks(out.Messages)
			var shape []string
			for _, b := range blocks {
				marker := ""
				switch {
				case b.Thinking != nil:
					marker = *b.Thinking
				case b.ID != nil:
					marker = *b.ID
				case b.ToolUseID != nil:
					marker = *b.ToolUseID
				default:
					marker = string(b.Type)
				}
				if len(shape) == 0 || shape[len(shape)-1] != marker {
					shape = append(shape, marker)
				}
			}
			want := "A,srvtoolu_01,B,srvtoolu_02,C,toolu_01Qn"
			if got := strings.Join(shape, ","); got != want {
				t.Fatalf("assistant turn reordered on egress\n got: %s\nwant: %s\nblocks: %v", got, want,
					thinkingAwareBlockTypes(blocks))
			}
			if last := blocks[len(blocks)-1]; last.Type != AnthropicContentBlockTypeToolUse {
				t.Fatalf("turn closes with %s, want the client tool_use", last.Type)
			}
		})
	}
}

// A non-streaming response with thinking between searches reaches the client in the order
// Anthropic produced it: one reasoning item per thinking run at its position in the
// /v1/responses output, the same blocks in place on /anthropic/v1/messages, and the output
// replayed as the next request's input rebuilds the turn unchanged.
func TestWebSearch_InterleavedThinkingKeepsOrderOnResponse(t *testing.T) {
	want := "thinking:th0 search the advisory,server_tool_use,web_search_tool_result," +
		"thinking:th3 search the fixed build,server_tool_use,web_search_tool_result," +
		"thinking:th6 check the hosts,tool_use"
	var resp AnthropicMessageResponse
	if err := json.Unmarshal([]byte(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6",
"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":10},"content":`+interleavedSearchTurn+`}`), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	neutral := resp.ToBifrostResponsesResponse(ctx)
	var items []string
	for _, o := range neutral.Output {
		items = append(items, string(*o.Type))
	}
	if got, wantItems := strings.Join(items, ","), "reasoning,web_search_call,reasoning,web_search_call,reasoning,function_call"; got != wantItems {
		t.Errorf("/v1/responses output items = %s, want %s", got, wantItems)
	}
	back := ToAnthropicResponsesResponse(ctx, neutral)
	if got := strings.Join(thinkingAwareBlockTypes(back.Content), ","); got != want {
		t.Errorf("/anthropic/v1/messages response content reordered\n got: %s\nwant: %s", got, want)
	}

	// A /v1/responses client sends the output items back as it received them.
	wire, err := providerUtils.MarshalSorted(neutral.Output)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	var input []schemas.ResponsesMessage
	if err := json.Unmarshal(wire, &input); err != nil {
		t.Fatalf("unmarshal output as input: %v", err)
	}
	var toolOutput schemas.ResponsesMessage
	if err := json.Unmarshal([]byte(`{"type":"function_call_output","call_id":"toolu_01Qn","output":"8 nodes Ready"}`), &toolOutput); err != nil {
		t.Fatalf("unmarshal function_call_output: %v", err)
	}
	replay, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic, Model: "claude-sonnet-4-6", Input: append(input, toolOutput),
	})
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	if got := strings.Join(thinkingAwareBlockTypes(webSearchAssistantBlocks(replay.Messages)), ","); got != want {
		t.Fatalf("replayed /v1/responses output reordered on egress\n got: %s\nwant: %s", got, want)
	}
}

// A response that ends in thinking (a max_tokens stop right after the model thought) keeps
// that thinking on /anthropic/v1/messages: the last reasoning item has nothing after it to
// join, and it is still part of what the model produced.
func TestWebSearch_TrailingThinkingKeptOnResponse(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name: "after a search",
			content: `[{"type":"thinking","thinking":"th0 search first","signature":"sig0"},
{"type":"server_tool_use","id":"srvtoolu_01","name":"web_search","input":{"query":"VMSA-2025-0013"}},
{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01","content":[{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"enc"}]},
{"type":"thinking","thinking":"th3 weigh the results","signature":"sig3"}]`,
			want: "thinking:th0 search first,server_tool_use,web_search_tool_result,thinking:th3 weigh the results",
		},
		{
			name:    "thinking only",
			content: `[{"type":"thinking","thinking":"th0 plan the answer","signature":"sig0"}]`,
			want:    "thinking:th0 plan the answer",
		},
		{
			name: "after text",
			content: `[{"type":"thinking","thinking":"th0 plan","signature":"sig0"},{"type":"text","text":"Part one."},
{"type":"thinking","thinking":"th2 plan part two","signature":"sig2"}]`,
			want: "thinking:th0 plan,text,thinking:th2 plan part two",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resp AnthropicMessageResponse
			if err := json.Unmarshal([]byte(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6",
"stop_reason":"max_tokens","usage":{"input_tokens":10,"output_tokens":10},"content":`+tc.content+`}`), &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			back := ToAnthropicResponsesResponse(ctx, resp.ToBifrostResponsesResponse(ctx))
			if got := strings.Join(thinkingAwareBlockTypes(back.Content), ","); got != tc.want {
				t.Fatalf("/anthropic/v1/messages response content\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}

// ptcThinkingTurn is a real claude-opus-5-5 turn (web_search_20260209 + web_fetch_20260209
// with adaptive thinking), with signatures, encrypted content and code trimmed: thinking
// runs sit between programmatic (code-execution-spawned) searches and fetches, as Anthropic
// returns them. Each signed thinking block must keep its position relative to the content
// before it, on the non-streaming response and on replay.
const ptcThinkingTurn = `[{"type":"thinking","thinking":"","signature":"CAQS2wUKEAgUGAI4AUIIdGhp"},
{"type":"server_tool_use","id":"srvtoolu_016wh5ET1VAfvzFrjRzRqczW","name":"code_execution","input":{"code":"r = await web_search({\"query\": \"Monzo Bank Limited Companies"},"caller":{"type":"direct"}},
{"type":"server_tool_use","id":"srvtoolu_011DgX34zbDQQK37J7tNTKkA","name":"web_search","input":{"query":"Monzo Bank Limited Companies House officers 09446231"},"caller":{"type":"code_execution_20260120","tool_id":"srvtoolu_016wh5ET1VAfvzFrjRzRqczW"}},
{"type":"web_search_tool_result","tool_use_id":"srvtoolu_011DgX34zbDQQK37J7tNTKkA","content":[{"type":"web_search_result","title":"MONZO BANK LIMITED people - Find and update company information - GOV.UK","url":"https://company-information.service.gov.uk/company/09446231/officers","encrypted_content":"ErsMCioIFhgCIiQx"}],"caller":{"type":"code_execution_20260120","tool_id":"srvtoolu_016wh5ET1VAfvzFrjRzRqczW"}},
{"type":"code_execution_tool_result","tool_use_id":"srvtoolu_016wh5ET1VAfvzFrjRzRqczW","content":{"type":"encrypted_code_execution_result","encrypted_stdout":"Eo4BCioIFhgCIiQx","stderr":"Traceback (most recent call last):\nTypeError: string indices must be integers, not 'str'\n","return_code":1,"content":[]}},
{"type":"server_tool_use","id":"srvtoolu_0165qHm8usLVLCqLdXNrzDKd","name":"code_execution","input":{"code":"import json\nr = await web_search({\"query\": \"Monzo Bank Limit"},"caller":{"type":"direct"}},
{"type":"server_tool_use","id":"srvtoolu_011U1zRMs3XzVpfMqE5rQq1Y","name":"web_search","input":{"query":"Monzo Bank Limited Companies House officers 09446231"},"caller":{"type":"code_execution_20260120","tool_id":"srvtoolu_0165qHm8usLVLCqLdXNrzDKd"}},
{"type":"web_search_tool_result","tool_use_id":"srvtoolu_011U1zRMs3XzVpfMqE5rQq1Y","content":[{"type":"web_search_result","title":"MONZO BANK LIMITED people - Find and update company information - GOV.UK","url":"https://company-information.service.gov.uk/company/09446231/officers","encrypted_content":"ErsMCioIFhgCIiQx"}],"caller":{"type":"code_execution_20260120","tool_id":"srvtoolu_0165qHm8usLVLCqLdXNrzDKd"}},
{"type":"code_execution_tool_result","tool_use_id":"srvtoolu_0165qHm8usLVLCqLdXNrzDKd","content":{"type":"encrypted_code_execution_result","encrypted_stdout":"EtcYCioIFhgCIiQx","stderr":"","return_code":0,"content":[]}},
{"type":"thinking","thinking":"","signature":"CAQSqwYKEAgUGAI4AUIIdGhp"},
{"type":"server_tool_use","id":"srvtoolu_01Wq9oJWk8ci5Ke6E5F7owCa","name":"code_execution","input":{"code":"f = await web_fetch({\"url\":\"https://company-information.serv"},"caller":{"type":"direct"}},
{"type":"server_tool_use","id":"srvtoolu_01FbGANR2PEvnPV3GLY5xUkr","name":"web_fetch","input":{"url":"https://company-information.service.gov.uk/company/09446231/officers"},"caller":{"type":"code_execution_20260120","tool_id":"srvtoolu_01Wq9oJWk8ci5Ke6E5F7owCa"}},
{"type":"web_fetch_tool_result","tool_use_id":"srvtoolu_01FbGANR2PEvnPV3GLY5xUkr","content":{"type":"web_fetch_tool_result_error","error_code":"url_not_allowed"},"caller":{"type":"code_execution_20260120","tool_id":"srvtoolu_01Wq9oJWk8ci5Ke6E5F7owCa"}},
{"type":"code_execution_tool_result","tool_use_id":"srvtoolu_01Wq9oJWk8ci5Ke6E5F7owCa","content":{"type":"code_execution_result","stdout":"{'type': 'web_fetch_tool_result_error', 'error_code': 'url_not_allowed'}\n","stderr":"","return_code":0,"content":[],"abort_reason":null}},
{"type":"text","text":"Let me get the full list of current officers from the registry page."},
{"type":"thinking","thinking":"","signature":"CAQSwAkKEAgUGAI4AUIIdGhp"},
{"type":"text","text":"Monzo was founded in London in 2015 by five people."}]`

// thinkingSegments collapses a turn to its thinking blocks (by signature, or by data when
// redacted) and, between them, the blocks produced there, sorted. A thinking block's
// signature binds to the content before it, so each one must keep the same blocks before
// it; the order of the blocks of one programmatic call between two thinking runs is not
// compared, since the converter rebuilds a nested call next to its code_execution pair and
// Anthropic accepts that.
func thinkingSegments(blocks []AnthropicContentBlock) []string {
	var out, segment []string
	flush := func() {
		if len(segment) > 0 {
			sort.Strings(segment)
			out = append(out, strings.Join(segment, " "))
			segment = nil
		}
	}
	for _, b := range blocks {
		switch {
		case b.Type == AnthropicContentBlockTypeThinking && b.Signature != nil:
			flush()
			out = append(out, "thinking:"+*b.Signature)
		case b.Type == AnthropicContentBlockTypeRedactedThinking && b.Data != nil:
			flush()
			out = append(out, "redacted_thinking:"+*b.Data)
		case b.ID != nil:
			segment = append(segment, string(b.Type)+":"+*b.ID)
		case b.ToolUseID != nil:
			segment = append(segment, string(b.Type)+":"+*b.ToolUseID)
		case b.Text != nil:
			segment = append(segment, string(b.Type)+":"+*b.Text)
		default:
			segment = append(segment, string(b.Type))
		}
	}
	flush()
	return out
}

// A non-streaming response with thinking between programmatic searches and fetches keeps
// each thinking block after the content it followed on /anthropic/v1/messages.
func TestWebSearch_ProgrammaticThinkingKeepsOrderOnResponse(t *testing.T) {
	var want []AnthropicContentBlock
	if err := json.Unmarshal([]byte(ptcThinkingTurn), &want); err != nil {
		t.Fatalf("unmarshal turn: %v", err)
	}
	var resp AnthropicMessageResponse
	if err := json.Unmarshal([]byte(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-opus-5-5",
"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":10},"content":`+ptcThinkingTurn+`}`), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	back := ToAnthropicResponsesResponse(ctx, resp.ToBifrostResponsesResponse(ctx))
	if got, want := strings.Join(thinkingSegments(back.Content), "\n"), strings.Join(thinkingSegments(want), "\n"); got != want {
		t.Fatalf("/anthropic/v1/messages response moved a thinking block\n got:\n%s\nwant:\n%s", got, want)
	}
}

// The same turn replayed as the assistant message of the next request (what a client that
// streamed it sends back) leaves with each thinking block after the content it followed.
func TestWebSearch_ProgrammaticThinkingKeepsOrderOnRequestRoundTrip(t *testing.T) {
	var want []AnthropicContentBlock
	if err := json.Unmarshal([]byte(ptcThinkingTurn), &want); err != nil {
		t.Fatalf("unmarshal turn: %v", err)
	}
	_, blocks := webSearchRequestRoundTrip(t, webSearchTurnBody("claude-opus-5-5", ptcThinkingTurn,
		`{"role":"user","content":"And when did they start?"}`))
	if got, want := strings.Join(thinkingSegments(blocks), "\n"), strings.Join(thinkingSegments(want), "\n"); got != want {
		t.Fatalf("replayed turn moved a thinking block\n got:\n%s\nwant:\n%s", got, want)
	}
}

// thinkingAwareBlockTypes is webSearchBlockTypes with each thinking block's text appended,
// so a reorder of thinking blocks shows in the diff.
func thinkingAwareBlockTypes(blocks []AnthropicContentBlock) []string {
	out := make([]string, 0, len(blocks))
	for _, b := range blocks {
		s := string(b.Type)
		if b.Thinking != nil {
			s += ":" + *b.Thinking
		}
		out = append(out, s)
	}
	return out
}

// A search that did return keeps its web_search_tool_result, including one that found
// nothing: an empty result is a finished search, not a pending one. The error case records
// current behavior, not the contract: the error code is not kept in the neutral item, so
// it replays as an empty result, which Anthropic accepts as a finished search.
func TestWebSearch_FinishedCallKeepsResultOnRequestRoundTrip(t *testing.T) {
	const use = `{"type":"server_tool_use","id":"srvtoolu_01Js","name":"web_search","input":{"query":"pod crashloop"}}`
	cases := []struct {
		name       string
		result     string
		wantStatus string
		wantURLs   int
	}{
		{"with sources", `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01Js","content":[
{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"enc"}]}`, "completed", 1},
		{"no sources", `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01Js","content":[]}`, "completed", 0},
		{"error", `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01Js","content":
{"type":"web_search_tool_result_error","error_code":"max_uses_exceeded"}}`, "completed", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assistant := "[" + use + "," + tc.result + `,{"type":"text","text":"Found it."}]`
			neutral, blocks := webSearchRequestRoundTrip(t, webSearchTurnBody("claude-sonnet-4-6", assistant, `{"role":"user","content":"thanks"}`))
			if got := webSearchCallStatus(t, neutral); got != tc.wantStatus {
				t.Errorf("neutral web_search_call status = %q, want %q", got, tc.wantStatus)
			}
			got := webSearchBlockTypes(blocks)
			if want := "server_tool_use,web_search_tool_result,text"; strings.Join(got, ",") != want {
				t.Fatalf("assistant turn = %v, want %s", got, want)
			}
			result := blocks[1]
			if result.ToolUseID == nil || *result.ToolUseID != "srvtoolu_01Js" {
				t.Errorf("result tool_use_id = %v, want srvtoolu_01Js", result.ToolUseID)
			}
			if result.Content == nil || len(result.Content.ContentBlocks) != tc.wantURLs {
				t.Errorf("result content = %+v, want %d sources", result.Content, tc.wantURLs)
			}
		})
	}
}

// /v1/responses and the Go SDK enter at the neutral types. An in_progress
// web_search_call is the pending search and stays bare; one with any other status, or
// none, is history from a provider that does not replay a result block (OpenAI, Gemini)
// and still gets the web_search_tool_result Anthropic requires beside a finished search.
func TestWebSearch_NeutralCallStatusDecidesResultBlock(t *testing.T) {
	user := schemas.ResponsesInputMessageRoleUser
	cases := []struct {
		name   string
		status *string
		want   string
	}{
		{"in_progress", schemas.Ptr("in_progress"), "tool_use,server_tool_use"},
		{"completed", schemas.Ptr("completed"), "tool_use,server_tool_use,web_search_tool_result"},
		{"failed", schemas.Ptr("failed"), "tool_use,server_tool_use,web_search_tool_result"},
		{"no status", nil, "tool_use,server_tool_use,web_search_tool_result"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Anthropic,
				Model:    "claude-sonnet-4-6",
				Input: []schemas.ResponsesMessage{
					{Role: &user, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("why are pods crashing?")}},
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Status: schemas.Ptr("completed"),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("toolu_01Qn"), Name: schemas.Ptr("kubectl"), Arguments: schemas.Ptr(`{"args":"get pods"}`),
						},
					},
					{
						ID:     schemas.Ptr("srvtoolu_01Js"),
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
						Status: tc.status,
						ResponsesToolMessage: &schemas.ResponsesToolMessage{Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{Type: "search", Query: schemas.Ptr("pod crashloop")},
						}},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("toolu_01Qn"),
							Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("CrashLoopBackOff")},
						},
					},
				},
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			out, err := ToAnthropicResponsesRequest(ctx, req)
			if err != nil {
				t.Fatalf("ToAnthropicResponsesRequest: %v", err)
			}
			if got := strings.Join(webSearchBlockTypes(webSearchAssistantBlocks(out.Messages)), ","); got != tc.want {
				t.Fatalf("assistant turn = %s, want %s", got, tc.want)
			}
		})
	}
}

// A non-streaming response that defers its search reaches the client the way Anthropic
// sent it: the neutral output item is in_progress (the status the streaming path already
// gives a search with no result yet), the /anthropic/v1/messages response carries the bare
// server_tool_use the client has to send back, and the /v1/responses output replays bare.
func TestWebSearch_PendingCallKeepsNoResultOnResponse(t *testing.T) {
	var resp AnthropicMessageResponse
	if err := json.Unmarshal([]byte(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6",
"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":10},"content":[
{"type":"tool_use","id":"toolu_01Qn","name":"kubectl","input":{"args":"get pods"}},
{"type":"server_tool_use","id":"srvtoolu_01Js","name":"web_search","input":{"query":"pod crashloop"}}]}`), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	neutral := resp.ToBifrostResponsesResponse(ctx)
	if got := webSearchCallStatus(t, neutral.Output); got != "in_progress" {
		t.Errorf("neutral web_search_call status = %q, want in_progress", got)
	}
	back := ToAnthropicResponsesResponse(ctx, neutral)
	if got, want := strings.Join(webSearchBlockTypes(back.Content), ","), "tool_use,server_tool_use"; got != want {
		t.Fatalf("response content = %s, want %s", got, want)
	}

	// A /v1/responses client sends the output items back as it received them. The
	// status has to survive that JSON round trip for the search to stay pending.
	wire, err := providerUtils.MarshalSorted(neutral.Output)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	var input []schemas.ResponsesMessage
	if err := json.Unmarshal(wire, &input); err != nil {
		t.Fatalf("unmarshal output as input: %v", err)
	}
	var toolOutput schemas.ResponsesMessage
	if err := json.Unmarshal([]byte(`{"type":"function_call_output","call_id":"toolu_01Qn","output":"CrashLoopBackOff"}`), &toolOutput); err != nil {
		t.Fatalf("unmarshal function_call_output: %v", err)
	}
	replay, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic, Model: "claude-sonnet-4-6", Input: append(input, toolOutput),
	})
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	if got, want := strings.Join(webSearchBlockTypes(webSearchAssistantBlocks(replay.Messages)), ","), "tool_use,server_tool_use"; got != want {
		t.Fatalf("replayed assistant turn = %s, want %s", got, want)
	}
}

// The three turns of a deferred search on the Anthropic wire: turn N defers the search
// beside a client tool, the client returns the tool result, and Anthropic opens turn N+1
// with the deferred search's web_search_tool_result before the model's text.
const (
	deferredTurnN        = `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01Qn","name":"kubectl","input":{"args":"get pods"}},{"type":"server_tool_use","id":"srvtoolu_01Js","name":"web_search","input":{"query":"pod crashloop"}}]}`
	deferredClientResult = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01Qn","content":"CrashLoopBackOff"}]}`
	deferredTurnNPlus1   = `{"role":"assistant","content":[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01Js","content":[{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"enc"}]},{"type":"text","text":"Found it."}]}`
)

// deferredConversationBody is the request after the continuation succeeded: the next user
// turn replays all three.
func deferredConversationBody(model string) string {
	return `{"model":"` + model + `","max_tokens":1024,
"tools":[{"type":"web_search_20250305","name":"web_search"},
{"name":"kubectl","input_schema":{"type":"object","properties":{"args":{"type":"string"}}}}],
"messages":[{"role":"user","content":"why are pods crashing?"},` + deferredTurnN + `,` + deferredClientResult + `,` + deferredTurnNPlus1 + `,
{"role":"user","content":"thanks"}]}`
}

// webSearchTurns groups the rebuilt messages into turns (consecutive messages of one role
// are one turn to Anthropic) and lists each turn's block types.
func webSearchTurns(messages []AnthropicMessage) []string {
	var turns []string
	var role AnthropicMessageRole
	for _, m := range messages {
		types := strings.Join(webSearchBlockTypes(m.Content.ContentBlocks), ",")
		if m.Content.ContentStr != nil {
			types = "text"
		}
		if len(turns) > 0 && m.Role == role {
			turns[len(turns)-1] += "," + types
			continue
		}
		role = m.Role
		turns = append(turns, string(m.Role)+":"+types)
	}
	return turns
}

// After the continuation, the deferred search's result arrives in the next assistant
// message, apart from its server_tool_use. Every later request replays that history, so the
// rebuilt request must keep each block in the turn Anthropic sent it in: dropping the late
// result leaves a server_tool_use with no result, and moving it next to its call recreates
// the 400 of turn 2.
func TestWebSearch_DeferredResultInNextMessageReplaysExactly(t *testing.T) {
	want := []string{
		"user:text",
		"assistant:tool_use,server_tool_use",
		"user:tool_result",
		"assistant:web_search_tool_result,text",
		"user:text",
	}
	for _, model := range []string{"claude-sonnet-4-6", "anthropic/claude-sonnet-4-6", "vertex/claude-sonnet-4-6", "azure/claude-sonnet-4-6"} {
		t.Run(model, func(t *testing.T) {
			var req AnthropicMessageRequest
			if err := json.Unmarshal([]byte(deferredConversationBody(model)), &req); err != nil {
				t.Fatalf("unmarshal request: %v", err)
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			neutral := req.ToBifrostResponsesRequest(ctx)

			var calls []schemas.ResponsesMessage
			for _, item := range neutral.Input {
				if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeWebSearchCall {
					calls = append(calls, item)
				}
			}
			if len(calls) != 2 || !isWebSearchPendingCall(&calls[0]) || !isWebSearchResultOnlyCall(&calls[1]) {
				t.Fatalf("want a pending call then a result-only call, got %+v", calls)
			}
			if *calls[1].ID != "srvtoolu_01Js" || len(calls[1].ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Sources) != 1 {
				t.Errorf("result-only call = %+v, want id srvtoolu_01Js with 1 source", calls[1])
			}

			out, err := ToAnthropicResponsesRequest(ctx, neutral)
			if err != nil {
				t.Fatalf("ToAnthropicResponsesRequest: %v", err)
			}
			if got := webSearchTurns(out.Messages); strings.Join(got, " | ") != strings.Join(want, " | ") {
				t.Fatalf("turns = %v\nwant    %v", got, want)
			}
			for _, b := range webSearchAssistantBlocks(out.Messages) {
				switch b.Type {
				case AnthropicContentBlockTypeServerToolUse:
					if *b.ID != "srvtoolu_01Js" || string(b.Input) != `{"query":"pod crashloop"}` {
						t.Errorf("server_tool_use = %s %s", *b.ID, b.Input)
					}
				case AnthropicContentBlockTypeWebSearchToolResult:
					if *b.ToolUseID != "srvtoolu_01Js" || b.Content == nil || len(b.Content.ContentBlocks) != 1 ||
						b.Content.ContentBlocks[0].EncryptedContent == nil || *b.Content.ContentBlocks[0].EncryptedContent != "enc" {
						t.Errorf("web_search_tool_result = %+v", b)
					}
				}
			}
		})
	}
}

// The non-streaming response to the continuation opens with the late result. The
// /anthropic/v1/messages response must carry it as Anthropic sent it (no second
// server_tool_use), and a /v1/responses client that replays every output item through JSON
// must get the same three turns rebuilt upstream.
func TestWebSearch_DeferredResultOnResponse(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	response := func(body string) *schemas.BifrostResponsesResponse {
		var resp AnthropicMessageResponse
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		return resp.ToBifrostResponsesResponse(ctx)
	}
	turnN := response(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use",
"usage":{"input_tokens":10,"output_tokens":10},"content":` + strings.TrimSuffix(strings.SplitN(deferredTurnN, `"content":`, 2)[1], "}") + `}`)
	turnNPlus1 := response(`{"id":"msg_02","type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn",
"usage":{"input_tokens":10,"output_tokens":10},"content":` + strings.TrimSuffix(strings.SplitN(deferredTurnNPlus1, `"content":`, 2)[1], "}") + `}`)

	if got := webSearchCallStatus(t, turnNPlus1.Output); got != "completed" || !isWebSearchResultOnlyCall(&turnNPlus1.Output[0]) {
		t.Fatalf("turn N+1 output[0] = %+v, want a completed result-only web_search_call", turnNPlus1.Output[0])
	}
	back := ToAnthropicResponsesResponse(ctx, turnNPlus1)
	if got, want := strings.Join(webSearchBlockTypes(back.Content), ","), "web_search_tool_result,text"; got != want {
		t.Fatalf("/anthropic/v1/messages response content = %s, want %s", got, want)
	}

	var input []schemas.ResponsesMessage
	wire := `[{"type":"message","role":"user","content":"why are pods crashing?"}`
	for _, items := range [][]schemas.ResponsesMessage{turnN.Output, nil, turnNPlus1.Output} {
		if items == nil {
			wire += `,{"type":"function_call_output","call_id":"toolu_01Qn","output":"CrashLoopBackOff"}`
			continue
		}
		for _, item := range items {
			b, err := providerUtils.MarshalSorted(item)
			if err != nil {
				t.Fatalf("marshal output item: %v", err)
			}
			wire += "," + string(b)
		}
	}
	wire += `,{"type":"message","role":"user","content":"thanks"}]`
	if err := json.Unmarshal([]byte(wire), &input); err != nil {
		t.Fatalf("unmarshal replayed input: %v", err)
	}
	replay, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-sonnet-4-6", Input: input})
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	want := "user:text | assistant:tool_use,server_tool_use | user:tool_result | assistant:web_search_tool_result,text | user:text"
	if got := strings.Join(webSearchTurns(replay.Messages), " | "); got != want {
		t.Fatalf("replayed turns = %s\nwant           %s", got, want)
	}
}

// Neutral input from /v1/responses or the Go SDK: a finished web_search_call with no query
// is the result of a search called in an earlier message and is sent as the result alone.
// A finished call with a query is a whole search (server_tool_use plus result), as is a call
// with no status, which is how history from other providers arrives.
func TestWebSearch_NeutralResultOnlyCallDecidesBlocks(t *testing.T) {
	query := schemas.Ptr("pod crashloop")
	cases := []struct {
		name   string
		id     string
		status *string
		query  *string
		want   string
	}{
		{"completed without query", "srvtoolu_01Js", schemas.Ptr("completed"), nil, "web_search_tool_result"},
		{"failed without query", "srvtoolu_01Js", schemas.Ptr("failed"), nil, "web_search_tool_result"},
		{"completed with query", "srvtoolu_01Js", schemas.Ptr("completed"), query, "server_tool_use,web_search_tool_result"},
		{"no status with query", "srvtoolu_01Js", nil, query, "server_tool_use,web_search_tool_result"},
		{"no status without query", "srvtoolu_01Js", nil, nil, "server_tool_use,web_search_tool_result"},
		{"in_progress with query", "srvtoolu_01Js", schemas.Ptr("in_progress"), query, "server_tool_use"},
		// OpenAI web_search_call items may finish without a query; they are whole searches.
		{"OpenAI completed without query", "ws_68c1", schemas.Ptr("completed"), nil, "server_tool_use,web_search_tool_result"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := &schemas.ResponsesMessage{
				ID:     schemas.Ptr(tc.id),
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				Status: tc.status,
				ResponsesToolMessage: &schemas.ResponsesToolMessage{Action: &schemas.ResponsesToolMessageActionStruct{
					ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{Type: "search", Query: tc.query},
				}},
			}
			if got := strings.Join(webSearchBlockTypes(convertBifrostWebSearchCallToAnthropicBlocks(msg)), ","); got != tc.want {
				t.Fatalf("blocks = %s, want %s", got, tc.want)
			}
		})
	}
}

// deferredSearchStream runs Anthropic SSE events through the provider stream converter
// and back to Anthropic SSE, the path of a streamed /anthropic/v1/messages request. It
// returns the neutral items closed by output_item.done, the client-facing events, and the
// output of the terminal response.completed.
func deferredSearchStream(t *testing.T, integration string, passthrough bool, events []string) ([]*schemas.ResponsesMessage, []*AnthropicStreamEvent, []schemas.ResponsesMessage) {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	if integration != "" {
		ctx.SetValue(schemas.BifrostContextKeyIntegrationType, integration)
	}
	if passthrough {
		SetResponsesStreamPassthrough(ctx)
	}
	state := newAdvisorStreamState()
	var done []*schemas.ResponsesMessage
	var out []*AnthropicStreamEvent
	var completed []schemas.ResponsesMessage
	seq := 0
	for _, raw := range events {
		var chunk AnthropicStreamEvent
		if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
			t.Fatalf("unmarshal event: %v", err)
		}
		responses, bErr, _ := chunk.ToBifrostResponsesStream(ctx, seq, state)
		if bErr != nil {
			t.Fatalf("ToBifrostResponsesStream: %v", bErr.Error)
		}
		for _, r := range responses {
			if r.SequenceNumber != seq {
				t.Fatalf("%s sequence number = %d, want %d", r.Type, r.SequenceNumber, seq)
			}
			seq++
			if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone {
				done = append(done, r.Item)
			}
			if r.Type == schemas.ResponsesStreamResponseTypeCompleted && r.Response != nil {
				completed = r.Response.Output
			}
			out = append(out, ToAnthropicResponsesStreamResponse(ctx, r)...)
		}
	}
	return done, out, completed
}

// webSearchStreamBlocks rebuilds the content blocks a client assembles from the stream:
// type plus, for server tools, the completed input or the result's tool_use_id. It fails
// on a block that is never closed or is closed twice.
func webSearchStreamBlocks(t *testing.T, events []*AnthropicStreamEvent) []string {
	t.Helper()
	open := map[int]*strings.Builder{}
	var order []int
	blocks := map[int]string{}
	for _, e := range events {
		switch e.Type {
		case AnthropicStreamEventTypeContentBlockStart:
			if _, dup := blocks[*e.Index]; dup {
				t.Fatalf("content block %d started twice", *e.Index)
			}
			b := e.ContentBlock
			desc := string(b.Type)
			if b.ToolUseID != nil {
				desc += ":" + *b.ToolUseID
			}
			blocks[*e.Index] = desc
			open[*e.Index] = &strings.Builder{}
			order = append(order, *e.Index)
		case AnthropicStreamEventTypeContentBlockDelta:
			if e.Delta != nil && e.Delta.PartialJSON != nil {
				open[*e.Index].WriteString(*e.Delta.PartialJSON)
			}
		case AnthropicStreamEventTypeContentBlockStop:
			input, ok := open[*e.Index]
			if !ok {
				t.Fatalf("content block %d stopped but not open", *e.Index)
			}
			if input.Len() > 0 {
				blocks[*e.Index] += input.String()
			}
			delete(open, *e.Index)
		}
	}
	if len(open) > 0 {
		t.Fatalf("content blocks left open: %v", open)
	}
	got := make([]string, 0, len(order))
	for i, idx := range order {
		if idx != i {
			t.Fatalf("content block indices %v are not 0..n-1", order)
		}
		got = append(got, blocks[idx])
	}
	return got
}

// completedWebSearchCall returns the web_search_call with id in a response.completed output.
func completedWebSearchCall(t *testing.T, output []schemas.ResponsesMessage, id string) *schemas.ResponsesMessage {
	t.Helper()
	for i := range output {
		if output[i].Type != nil && *output[i].Type == schemas.ResponsesMessageTypeWebSearchCall && output[i].ID != nil && *output[i].ID == id {
			return &output[i]
		}
	}
	t.Fatalf("response.completed output (%d items) has no web_search_call %s", len(output), id)
	return nil
}

var (
	deferredSearchTurnNEvents = []string{
		`{"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":5,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_01Qn","name":"kubectl","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"args\":\"get pods\"}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"server_tool_use","id":"srvtoolu_01Js","name":"web_search","input":{"query":"pod crashloop"}}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`,
	}
	deferredSearchTurnNPlus1Events = []string{
		`{"type":"message_start","message":{"id":"msg_02","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":5,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01Js","content":[{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"enc"}]}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Found it."}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`,
	}
)

// Streamed, a deferred search used to leave its server_tool_use open with input {} and
// never emit output_item.done, and the next message's late result was dropped as an
// unmatched block. The client must receive both turns as Anthropic streamed them, and
// /v1/responses clients must get an output_item.done for each search item.
func TestWebSearchStream_DeferredSearchAndLateResult(t *testing.T) {
	for _, integration := range []string{"", "anthropic"} {
		for _, passthrough := range []bool{false, true} {
			t.Run("integration="+integration+"/passthrough="+map[bool]string{false: "off", true: "on"}[passthrough], func(t *testing.T) {
				done, events, completed := deferredSearchStream(t, integration, passthrough, deferredSearchTurnNEvents)
				if got, want := strings.Join(webSearchStreamBlocks(t, events), " | "), `tool_use{"args":"get pods"} | server_tool_use{"query":"pod crashloop"}`; got != want {
					t.Fatalf("turn N blocks = %s\nwant          %s", got, want)
				}
				if len(done) != 2 || !isWebSearchPendingCall(done[1]) || done[1].ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Query == nil {
					t.Fatalf("turn N output_item.done items = %+v, want the function_call then an in_progress web_search_call with its query", done)
				}
				// Clients that rebuild history from response.completed need the search too.
				if call := completedWebSearchCall(t, completed, "srvtoolu_01Js"); !isWebSearchPendingCall(call) {
					t.Errorf("turn N response.completed web_search_call = %+v, want in_progress", call)
				}

				done, events, completed = deferredSearchStream(t, integration, passthrough, deferredSearchTurnNPlus1Events)
				if got, want := strings.Join(webSearchStreamBlocks(t, events), " | "), "web_search_tool_result:srvtoolu_01Js | text"; got != want {
					t.Fatalf("turn N+1 blocks = %s\nwant            %s", got, want)
				}
				if len(done) != 2 || !isWebSearchResultOnlyCall(done[0]) ||
					len(done[0].ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Sources) != 1 {
					t.Fatalf("turn N+1 output_item.done items = %+v, want a result-only web_search_call with 1 source, then the message", done)
				}
				if call := completedWebSearchCall(t, completed, "srvtoolu_01Js"); !isWebSearchResultOnlyCall(call) {
					t.Errorf("turn N+1 response.completed web_search_call = %+v, want the result-only call", call)
				}
				for _, e := range events {
					if e.Type == AnthropicStreamEventTypeContentBlockStart && e.ContentBlock.Type == AnthropicContentBlockTypeWebSearchToolResult &&
						(e.ContentBlock.Content == nil || len(e.ContentBlock.Content.ContentBlocks) != 1) {
						t.Errorf("late web_search_tool_result content = %+v, want its 1 search result", e.ContentBlock.Content)
					}
				}
			})
		}
	}
}

// A search that ran and found nothing still ends with a web_search_tool_result on the
// stream. Without it the client replays a server_tool_use with no result, which this
// change sends bare and Anthropic rejects mid-history.
func TestWebSearchStream_EmptyResultKeepsResultBlock(t *testing.T) {
	_, events, completed := deferredSearchStream(t, "", false, []string{
		`{"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":5,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_01Js","name":"web_search","input":{"query":"pod crashloop"}}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01Js","content":[]}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Nothing found."}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`,
	})
	if got, want := strings.Join(webSearchStreamBlocks(t, events), " | "), `server_tool_use{"query":"pod crashloop"} | web_search_tool_result:srvtoolu_01Js | text`; got != want {
		t.Fatalf("blocks = %s\nwant     %s", got, want)
	}
	if call := completedWebSearchCall(t, completed, "srvtoolu_01Js"); call.Status == nil || *call.Status != "completed" ||
		call.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Query == nil {
		t.Errorf("response.completed web_search_call = %+v, want the completed search with its query", call)
	}
}

// A web_search_call whose output_item.added opened a server_tool_use and whose done item
// finished without a query (OpenAI may omit it) is a whole search, not a late result: the
// open block is closed before the result, never restarted at the same index.
func TestWebSearchStream_QuerylessDoneAfterOpenBlockStaysBalanced(t *testing.T) {
	for _, id := range []string{"srvtoolu_01Js", "ws_68c1"} {
		t.Run(id, func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			added := &schemas.ResponsesMessage{ID: schemas.Ptr(id), Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall), Status: schemas.Ptr("in_progress")}
			done := &schemas.ResponsesMessage{
				ID: schemas.Ptr(id), Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall), Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{Action: &schemas.ResponsesToolMessageActionStruct{
					ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{Type: "search", Sources: []schemas.ResponsesWebSearchToolCallActionSearchSource{{Type: "url", URL: "https://example.com/a"}}},
				}},
			}
			events := ToAnthropicResponsesStreamResponse(ctx, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: added, OutputIndex: schemas.Ptr(0)})
			events = append(events, ToAnthropicResponsesStreamResponse(ctx, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, Item: done, OutputIndex: schemas.Ptr(0)})...)
			if got, want := strings.Join(webSearchStreamBlocks(t, events), " | "), "server_tool_use | web_search_tool_result:"+id; got != want {
				t.Fatalf("blocks = %s\nwant     %s", got, want)
			}
		})
	}
}

// BenchmarkWebSearchRequestRoundTrip measures the request path for a turn that holds a
// finished search (the common case), for one that holds a pending search, for the
// history after a deferred search continued (its result in the next assistant message),
// and for a turn that interleaves thinking with two searches.
func BenchmarkWebSearchRequestRoundTrip(b *testing.B) {
	const use = `{"type":"server_tool_use","id":"srvtoolu_01Js","name":"web_search","input":{"query":"pod crashloop"}}`
	bodies := map[string]string{
		"finished": webSearchTurnBody("claude-sonnet-4-6", "["+use+`,{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01Js","content":[
{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"enc"}]},{"type":"text","text":"Found it."}]`,
			`{"role":"user","content":"thanks"}`),
		"pending": webSearchTurnBody("claude-sonnet-4-6",
			`[{"type":"tool_use","id":"toolu_01Qn","name":"kubectl","input":{"args":"get pods"}},`+use+"]",
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01Qn","content":"CrashLoopBackOff"}]}`),
		"continued":   deferredConversationBody("claude-sonnet-4-6"),
		"interleaved": webSearchTurnBody("claude-sonnet-4-6", interleavedSearchTurn, interleavedSearchFollowUp),
	}
	for _, name := range []string{"finished", "pending", "continued", "interleaved"} {
		b.Run(name, func(b *testing.B) {
			var req AnthropicMessageRequest
			if err := json.Unmarshal([]byte(bodies[name]), &req); err != nil {
				b.Fatal(err)
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ToAnthropicResponsesRequest(ctx, req.ToBifrostResponsesRequest(ctx)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkWebSearchStream measures a streamed turn through the provider converter and back
// to Anthropic SSE: a search that finished in the turn (the common case), a deferred search,
// and the next message carrying the deferred search's result.
// BenchmarkWebSearchResponseRoundTrip measures the non-streaming response path (Anthropic
// response -> /v1/responses output -> /anthropic/v1/messages response) for a turn with
// one search and text, and for a turn that interleaves thinking with two searches.
func BenchmarkWebSearchResponseRoundTrip(b *testing.B) {
	const finished = `[{"type":"thinking","thinking":"search first","signature":"sig0"},
{"type":"server_tool_use","id":"srvtoolu_01Js","name":"web_search","input":{"query":"pod crashloop"}},
{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01Js","content":[{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"enc"}]},
{"type":"text","text":"Found it."}]`
	contents := map[string]string{"finished": finished, "interleaved": interleavedSearchTurn}
	for _, name := range []string{"finished", "interleaved"} {
		b.Run(name, func(b *testing.B) {
			var resp AnthropicMessageResponse
			if err := json.Unmarshal([]byte(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6",
"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":10},"content":`+contents[name]+`}`), &resp); err != nil {
				b.Fatal(err)
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if ToAnthropicResponsesResponse(ctx, resp.ToBifrostResponsesResponse(ctx)) == nil {
					b.Fatal("nil response")
				}
			}
		})
	}
}

func BenchmarkWebSearchStream(b *testing.B) {
	finished := []string{
		deferredSearchTurnNEvents[0],
		`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_01Js","name":"web_search","input":{"query":"pod crashloop"}}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01Js","content":[{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"enc"}]}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`,
	}
	streams := map[string][]string{"finished": finished, "deferred": deferredSearchTurnNEvents, "late result": deferredSearchTurnNPlus1Events}
	for _, name := range []string{"finished", "deferred", "late result"} {
		b.Run(name, func(b *testing.B) {
			chunks := make([]AnthropicStreamEvent, len(streams[name]))
			for i, raw := range streams[name] {
				if err := json.Unmarshal([]byte(raw), &chunks[i]); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
				state := newAdvisorStreamState()
				seq := 0
				for i := range chunks {
					responses, _, _ := chunks[i].ToBifrostResponsesStream(ctx, seq, state)
					for _, r := range responses {
						seq++
						_ = ToAnthropicResponsesStreamResponse(ctx, r)
					}
				}
			}
		})
	}
}
