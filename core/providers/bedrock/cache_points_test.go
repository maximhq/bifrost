package bedrock

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"testing"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

func cachePoint() *BedrockCachePoint {
	return &BedrockCachePoint{Type: BedrockCachePointTypeDefault}
}

// TestStripCachePoints_MessageBlocks — standalone CachePoint content blocks are
// removed; non-CachePoint blocks survive untouched.
func TestStripCachePoints_MessageBlocks(t *testing.T) {
	req := &BedrockConverseRequest{
		Messages: []BedrockMessage{
			{
				Role: BedrockMessageRoleUser,
				Content: []BedrockContentBlock{
					{Text: schemas.Ptr("hello")},
					{CachePoint: cachePoint()},
					{Text: schemas.Ptr("world")},
				},
			},
		},
	}

	stripCachePointsFromBedrockRequest(req)

	blocks := req.Messages[0].Content
	if len(blocks) != 2 {
		t.Fatalf("expected 2 blocks after stripping, got %d", len(blocks))
	}
	if blocks[0].Text == nil || *blocks[0].Text != "hello" {
		t.Errorf("expected first block text='hello', got %+v", blocks[0])
	}
	if blocks[1].Text == nil || *blocks[1].Text != "world" {
		t.Errorf("expected second block text='world', got %+v", blocks[1])
	}
}

// TestStripCachePoints_NestedToolResultContent — CachePoint blocks inside a
// ToolResult's Content slice are filtered out; the tool result itself survives.
func TestStripCachePoints_NestedToolResultContent(t *testing.T) {
	req := &BedrockConverseRequest{
		Messages: []BedrockMessage{
			{
				Role: BedrockMessageRoleUser,
				Content: []BedrockContentBlock{
					{
						ToolResult: &BedrockToolResult{
							ToolUseID: "call_1",
							Content: []BedrockContentBlock{
								{Text: schemas.Ptr("result text")},
								{CachePoint: cachePoint()},
							},
						},
					},
				},
			},
		},
	}

	stripCachePointsFromBedrockRequest(req)

	inner := req.Messages[0].Content[0].ToolResult.Content
	if len(inner) != 1 {
		t.Fatalf("expected 1 inner block after stripping, got %d", len(inner))
	}
	if inner[0].Text == nil || *inner[0].Text != "result text" {
		t.Errorf("expected inner text block to survive, got %+v", inner[0])
	}
}

// TestStripCachePoints_SystemMessagesDropCachePointOnly — a system message
// that contained only a CachePoint (text==nil) is removed entirely; a real
// text system message is kept.
func TestStripCachePoints_SystemMessagesDropCachePointOnly(t *testing.T) {
	req := &BedrockConverseRequest{
		System: []BedrockSystemMessage{
			{Text: schemas.Ptr("You are helpful.")},
			{CachePoint: cachePoint()}, // cache-point-only → must be removed
			{Text: schemas.Ptr("Be concise.")},
		},
	}

	stripCachePointsFromBedrockRequest(req)

	if len(req.System) != 2 {
		t.Fatalf("expected 2 system messages after stripping, got %d", len(req.System))
	}
	if req.System[0].Text == nil || *req.System[0].Text != "You are helpful." {
		t.Errorf("first system message wrong: %+v", req.System[0])
	}
	if req.System[1].Text == nil || *req.System[1].Text != "Be concise." {
		t.Errorf("second system message wrong: %+v", req.System[1])
	}
}

// TestStripCachePoints_SystemMessageClearsCachePoint — a system message that
// has both Text and CachePoint keeps its Text and loses only the CachePoint.
func TestStripCachePoints_SystemMessageClearsCachePoint(t *testing.T) {
	req := &BedrockConverseRequest{
		System: []BedrockSystemMessage{
			{Text: schemas.Ptr("sys prompt"), CachePoint: cachePoint()},
		},
	}

	stripCachePointsFromBedrockRequest(req)

	if len(req.System) != 1 {
		t.Fatalf("expected system message to survive (has text), got %d entries", len(req.System))
	}
	if req.System[0].CachePoint != nil {
		t.Errorf("expected CachePoint to be cleared, still set: %+v", req.System[0].CachePoint)
	}
	if req.System[0].Text == nil || *req.System[0].Text != "sys prompt" {
		t.Errorf("expected text to be preserved, got %+v", req.System[0])
	}
}

// TestStripCachePoints_ToolConfigCachePoints — cache-point-only tool entries
// are removed entirely (same as system messages); real tool specs survive.
func TestStripCachePoints_ToolConfigCachePoints(t *testing.T) {
	req := &BedrockConverseRequest{
		ToolConfig: &BedrockToolConfig{
			Tools: []BedrockTool{
				{ToolSpec: &BedrockToolSpec{Name: "get_weather"}},
				{CachePoint: cachePoint()}, // cache-point-only → must be removed
			},
		},
	}

	stripCachePointsFromBedrockRequest(req)

	tools := req.ToolConfig.Tools
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool after stripping cache-point-only entry, got %d", len(tools))
	}
	if tools[0].ToolSpec == nil || tools[0].ToolSpec.Name != "get_weather" {
		t.Errorf("expected real tool to survive, got %+v", tools[0])
	}
}

// TestStripCachePoints_NilToolConfig — no panic when ToolConfig is nil.
func TestStripCachePoints_NilToolConfig(t *testing.T) {
	req := &BedrockConverseRequest{}
	// Should not panic.
	stripCachePointsFromBedrockRequest(req)
}

// TestStripCachePoints_EmptyRequest — no panic and no mutation on an empty request.
func TestStripCachePoints_EmptyRequest(t *testing.T) {
	req := &BedrockConverseRequest{}
	stripCachePointsFromBedrockRequest(req)
	if len(req.Messages) != 0 || len(req.System) != 0 {
		t.Errorf("expected empty request to remain empty, got %+v", req)
	}
}

func cachePointTTL(ttl BedrockCacheWriteTTL) *BedrockCachePoint {
	return &BedrockCachePoint{Type: BedrockCachePointTypeDefault, TTL: schemas.Ptr(string(ttl))}
}

// TestDowngradeExtendedCacheTTL — 1h cache TTLs across messages, nested tool
// results, system, and tools are dropped to default; 5m and unset TTLs are
// untouched and the cache points themselves are preserved.
func TestDowngradeExtendedCacheTTL(t *testing.T) {
	req := &BedrockConverseRequest{
		Messages: []BedrockMessage{
			{
				Role: BedrockMessageRoleUser,
				Content: []BedrockContentBlock{
					{Text: schemas.Ptr("hello"), CachePoint: cachePointTTL(BedrockCacheWriteTTL1h)},
					{Text: schemas.Ptr("world"), CachePoint: cachePointTTL(BedrockCacheWriteTTL5m)},
					{
						ToolResult: &BedrockToolResult{
							ToolUseID: "call_1",
							Content: []BedrockContentBlock{
								{Text: schemas.Ptr("tr"), CachePoint: cachePointTTL(BedrockCacheWriteTTL1h)},
							},
						},
					},
				},
			},
		},
		System:     []BedrockSystemMessage{{Text: schemas.Ptr("sys"), CachePoint: cachePointTTL(BedrockCacheWriteTTL1h)}},
		ToolConfig: &BedrockToolConfig{Tools: []BedrockTool{{ToolSpec: &BedrockToolSpec{Name: "t"}, CachePoint: cachePointTTL(BedrockCacheWriteTTL1h)}}},
	}

	downgradeExtendedCacheTTLInBedrockRequest(req)

	blocks := req.Messages[0].Content
	if cp := blocks[0].CachePoint; cp == nil || cp.TTL != nil {
		t.Errorf("expected 1h message cache point downgraded to nil TTL, got %+v", cp)
	}
	if cp := blocks[1].CachePoint; cp == nil || cp.TTL == nil || *cp.TTL != string(BedrockCacheWriteTTL5m) {
		t.Errorf("expected 5m cache point preserved, got %+v", cp)
	}
	if cp := blocks[2].ToolResult.Content[0].CachePoint; cp == nil || cp.TTL != nil {
		t.Errorf("expected nested 1h tool-result cache point downgraded, got %+v", cp)
	}
	if cp := req.System[0].CachePoint; cp == nil || cp.TTL != nil {
		t.Errorf("expected 1h system cache point downgraded, got %+v", cp)
	}
	if cp := req.ToolConfig.Tools[0].CachePoint; cp == nil || cp.TTL != nil {
		t.Errorf("expected 1h tool cache point downgraded, got %+v", cp)
	}
}

// TestDowngradeExtendedCacheTTL_NilSafe — no panic on nil tool config / cache points.
func TestDowngradeExtendedCacheTTL_NilSafe(t *testing.T) {
	req := &BedrockConverseRequest{
		Messages: []BedrockMessage{{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("hi")}}}},
	}
	downgradeExtendedCacheTTLInBedrockRequest(req)
}

// TestBedrockModelSupportsExtendedCacheTTL — only Anthropic models support 1h TTL.
func TestBedrockModelSupportsExtendedCacheTTL(t *testing.T) {
	cases := map[string]bool{
		"anthropic.claude-sonnet-4-5": true,
		"amazon.nova-pro-v1:0":        false,
		"minimax.minimax-m2.5":        false,
	}
	for model, want := range cases {
		if got := schemas.BedrockModelSupportsExtendedCacheTTL(model); got != want {
			t.Errorf("BedrockModelSupportsExtendedCacheTTL(%q) = %v, want %v", model, got, want)
		}
	}
}

// TestToBedrockConverseStreamResponse_CopiesCacheTokens guards the streaming Converse
// path against dropping prompt-cache token counts (issue #4746). Cached tokens are folded
// into InputTokens upstream, so the converter must copy them into the cache fields AND
// subtract them back out of InputTokens.
func TestToBedrockConverseStreamResponse_CopiesCacheTokens(t *testing.T) {
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{
				InputTokens:  2660, // cached tokens folded in (as FinalizeBedrockStream does)
				OutputTokens: 4,
				TotalTokens:  2664,
				InputTokensDetails: &schemas.ResponsesResponseInputTokens{
					CachedReadTokens: 2647,
				},
			},
		},
	}

	event, err := ToBedrockConverseStreamResponse(resp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event == nil || event.Usage == nil {
		t.Fatal("expected usage on completed event")
	}
	if event.Usage.CacheReadInputTokens != 2647 {
		t.Errorf("CacheReadInputTokens: want 2647, got %d", event.Usage.CacheReadInputTokens)
	}
	// Cached tokens must be subtracted so inputTokens is not double-counted.
	if event.Usage.InputTokens != 13 {
		t.Errorf("InputTokens: want 13 (cached subtracted), got %d", event.Usage.InputTokens)
	}
}

// TestBuildBedrockTokenUsage_StreamMatchesNonStream asserts the streaming and non-streaming
// Converse converters report identical usage from the same Responses usage — the drift that
// caused issue #4746. Exercises cache write + 5m/1h breakdown in addition to cache read.
func TestBuildBedrockTokenUsage_StreamMatchesNonStream(t *testing.T) {
	usage := &schemas.ResponsesResponseUsage{
		InputTokens:  2660, // cached read + write folded in
		OutputTokens: 4,
		TotalTokens:  2664,
		InputTokensDetails: &schemas.ResponsesResponseInputTokens{
			CachedReadTokens:  2000,
			CachedWriteTokens: 647,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens5m: 600,
				CachedWriteTokens1h: 47,
			},
		},
	}

	streamResp := &schemas.BifrostResponsesStreamResponse{
		Type:     schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{Usage: usage},
	}
	streamEvent, err := ToBedrockConverseStreamResponse(streamResp)
	if err != nil {
		t.Fatalf("stream conversion error: %v", err)
	}

	nonStreamResp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{Usage: usage})
	if err != nil {
		t.Fatalf("non-stream conversion error: %v", err)
	}

	if streamEvent.Usage == nil || nonStreamResp.Usage == nil {
		t.Fatal("expected usage on both converters")
	}
	if !reflect.DeepEqual(streamEvent.Usage, nonStreamResp.Usage) {
		t.Errorf("usage mismatch:\n  stream:     %+v\n  non-stream: %+v", *streamEvent.Usage, *nonStreamResp.Usage)
	}
	// Spot-check the expected values: 2660 - 2000 - 647 = 13.
	if streamEvent.Usage.InputTokens != 13 {
		t.Errorf("InputTokens: want 13, got %d", streamEvent.Usage.InputTokens)
	}
	if streamEvent.Usage.CacheReadInputTokens != 2000 || streamEvent.Usage.CacheWriteInputTokens != 647 {
		t.Errorf("cache tokens: want read=2000 write=647, got read=%d write=%d",
			streamEvent.Usage.CacheReadInputTokens, streamEvent.Usage.CacheWriteInputTokens)
	}
}

// TestToBedrockChatCompletionRequest_ToolCallCacheControlBecomesCachePoint — a
// cache_control on a chat tool_calls entry becomes a standalone cachePoint block
// directly after the toolUse it was placed on; unmarked siblings get none.
func TestToBedrockChatCompletionRequest_ToolCallCacheControlBecomesCachePoint(t *testing.T) {
	ttl := "1h"
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "anthropic.claude-sonnet-4-6",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("weather in paris and berlin?")},
			},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{
						{
							ID:           schemas.Ptr("toolu_paris"),
							Type:         schemas.Ptr(string(schemas.ChatToolTypeFunction)),
							Function:     schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_weather"), Arguments: `{"city":"Paris"}`},
							CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: &ttl},
						},
						{
							ID:       schemas.Ptr("toolu_berlin"),
							Type:     schemas.Ptr(string(schemas.ChatToolTypeFunction)),
							Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_weather"), Arguments: `{"city":"Berlin"}`},
						},
					},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("toolu_paris")},
				Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("18C")},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("toolu_berlin")},
				Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("15C")},
			},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToBedrockChatCompletionRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var assistant *BedrockMessage
	for i := range result.Messages {
		if result.Messages[i].Role == BedrockMessageRoleAssistant {
			assistant = &result.Messages[i]
		}
	}
	if assistant == nil {
		t.Fatal("expected an assistant message in the converted request")
	}
	blocks := assistant.Content
	if len(blocks) != 3 {
		t.Fatalf("expected [toolUse, cachePoint, toolUse], got %d blocks: %+v", len(blocks), blocks)
	}
	if blocks[0].ToolUse == nil || blocks[0].ToolUse.ToolUseID != "toolu_paris" {
		t.Fatalf("block 0 must be the paris toolUse, got %+v", blocks[0])
	}
	if blocks[1].CachePoint == nil {
		t.Fatalf("expected a cachePoint directly after the marked toolUse, got %+v", blocks[1])
	}
	if blocks[1].CachePoint.Type != BedrockCachePointTypeDefault {
		t.Errorf("cachePoint type = %q, want %q", blocks[1].CachePoint.Type, BedrockCachePointTypeDefault)
	}
	if blocks[1].CachePoint.TTL == nil || *blocks[1].CachePoint.TTL != "1h" {
		t.Errorf("cachePoint ttl must carry the marker's 1h ttl, got %+v", blocks[1].CachePoint.TTL)
	}
	if blocks[2].ToolUse == nil || blocks[2].ToolUse.ToolUseID != "toolu_berlin" {
		t.Fatalf("block 2 must be the unmarked berlin toolUse with no cachePoint after it, got %+v", blocks[2])
	}
}

// TestToBedrockChatCompletionRequest_TopLevelCacheControlBecomesCachePoint is the Chat
// Completions twin of the Anthropic-ingress test for issue #8541: a top-level cache_control
// carried in ExtraParams becomes a cachePoint after the last cacheable block of the last message.
func TestToBedrockChatCompletionRequest_TopLevelCacheControlBecomesCachePoint(t *testing.T) {
	extra := map[string]interface{}{"cache_control": map[string]interface{}{"type": "ephemeral"}}
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "eu.anthropic.claude-sonnet-5-5",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("You are terse.")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Say OK.")}},
		},
		Params: &schemas.ChatParameters{ExtraParams: extra},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToBedrockChatCompletionRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Messages) == 0 {
		t.Fatal("expected messages in the converted request")
	}
	last := result.Messages[len(result.Messages)-1].Content
	if len(last) < 2 || last[len(last)-1].CachePoint == nil {
		t.Fatalf("expected [text, cachePoint] on the last message, got %+v", last)
	}
	if _, ok := result.ExtraParams["cache_control"]; ok {
		t.Errorf("cache_control must not be forwarded as an unknown field, ExtraParams = %+v", result.ExtraParams)
	}
	if _, ok := req.Params.ExtraParams["cache_control"]; !ok {
		t.Errorf("the shared Bifrost request must keep cache_control for fallbacks")
	}
}

// BenchmarkToBedrockResponsesRequestTopLevelCacheControl measures the automatic-caching
// translation (issue #8541) and the Converse-only key drop. "absent" is the common case and must
// not allocate more than before; "present", "safeguards" and "both" each pay one ExtraParams clone.
func BenchmarkToBedrockResponsesRequestTopLevelCacheControl(b *testing.B) {
	build := func(extra map[string]interface{}) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "eu.anthropic.claude-sonnet-5-5",
			Input: []schemas.ResponsesMessage{
				{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("You are terse.")}},
				{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Say OK.")}},
			},
			Params: &schemas.ResponsesParameters{ExtraParams: extra},
		}
	}
	cases := []struct {
		name  string
		extra func() map[string]interface{}
	}{
		{"absent", func() map[string]interface{} {
			return map[string]interface{}{"requestMetadata": map[string]string{"k": "v"}}
		}},
		{"present", func() map[string]interface{} {
			return map[string]interface{}{"cache_control": &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}}
		}},
		{"safeguards", func() map[string]interface{} {
			return map[string]interface{}{"safeguards": json.RawMessage(`[{"type":"dangerous_tool_use","classifier_context":{}}]`)}
		}},
		{"both", func() map[string]interface{} {
			return map[string]interface{}{
				"cache_control": &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
				"safeguards":    json.RawMessage(`[{"type":"dangerous_tool_use","classifier_context":{}}]`),
			}
		}},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				req := build(c.extra())
				b.StartTimer()
				if _, err := ToBedrockResponsesRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkToBedrockChatCompletionRequestConverseOnlyParams measures the chat Converse builder's
// extra-param copy. "absent" is the common case and must not allocate more than before; a request
// carrying cache_control, safeguards or both pays one ExtraParams clone.
func BenchmarkToBedrockChatCompletionRequestConverseOnlyParams(b *testing.B) {
	safeguards := json.RawMessage(`[{"type":"dangerous_tool_use","classifier_context":{}}]`)
	build := func(extra map[string]interface{}) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-haiku-4-5-20251001-v1:0",
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("You are terse.")}},
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Say OK.")}},
			},
			Params: &schemas.ChatParameters{ExtraParams: extra},
		}
	}
	cases := []struct {
		name  string
		extra func() map[string]interface{}
	}{
		{"absent", func() map[string]interface{} {
			return map[string]interface{}{"requestMetadata": map[string]string{"k": "v"}}
		}},
		{"cache_control", func() map[string]interface{} {
			return map[string]interface{}{"cache_control": &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}}
		}},
		{"safeguards", func() map[string]interface{} { return map[string]interface{}{"safeguards": safeguards} }},
		{"both", func() map[string]interface{} {
			return map[string]interface{}{"cache_control": &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}, "safeguards": safeguards}
		}},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				req := build(c.extra())
				b.StartTimer()
				if _, err := ToBedrockChatCompletionRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestToBedrockChatCompletionRequest_TypedTopLevelCacheControl pins the PR #8573 review finding
// that a Go SDK caller setting the typed ChatParameters.CacheControl (with no ExtraParams) still
// gets the automatic cachePoint, and that the typed field wins when both carry a marker.
func TestToBedrockChatCompletionRequest_TypedTopLevelCacheControl(t *testing.T) {
	oneHour, fiveMin := "1h", "5m"
	build := func(params *schemas.ChatParameters) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "eu.anthropic.claude-sonnet-5-5",
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("You are terse.")}},
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Say OK.")}},
			},
			Params: params,
		}
	}
	lastCachePoint := func(t *testing.T, req *schemas.BifrostChatRequest) *BedrockCachePoint {
		t.Helper()
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		result, err := ToBedrockChatCompletionRequest(ctx, req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		last := result.Messages[len(result.Messages)-1].Content
		if len(last) < 2 || last[len(last)-1].CachePoint == nil {
			t.Fatalf("expected [text, cachePoint] on the last message, got %+v", last)
		}
		return last[len(last)-1].CachePoint
	}

	t.Run("typed field alone", func(t *testing.T) {
		cp := lastCachePoint(t, build(&schemas.ChatParameters{
			CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: &oneHour},
		}))
		if cp.TTL == nil || *cp.TTL != "1h" {
			t.Errorf("cachePoint ttl = %v, want 1h", cp.TTL)
		}
	})

	t.Run("typed field wins over ExtraParams", func(t *testing.T) {
		cp := lastCachePoint(t, build(&schemas.ChatParameters{
			CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: &oneHour},
			ExtraParams:  map[string]interface{}{"cache_control": map[string]interface{}{"type": "ephemeral", "ttl": fiveMin}},
		}))
		if cp.TTL == nil || *cp.TTL != "1h" {
			t.Errorf("cachePoint ttl = %v, want the typed field's 1h", cp.TTL)
		}
	})
}

// TestTopLevelCacheControlTTLConflict pins the PR #8573 review finding on TTL conflicts: when the
// block the automatic breakpoint would land on already carries an explicit marker, a matching TTL
// is a no-op and a different TTL is a caller error (400), as on the Claude API, instead of the
// explicit TTL silently replacing the requested retention.
func TestTopLevelCacheControlTTLConflict(t *testing.T) {
	oneHour := "1h"
	convert := func(topTTL *string, input []schemas.ChatMessage) (*BedrockConverseRequest, error) {
		req := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "eu.anthropic.claude-sonnet-5-5",
			Input:    input,
			Params: &schemas.ChatParameters{
				CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: topTTL},
			},
		}
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		return ToBedrockChatCompletionRequest(ctx, req)
	}
	markedUser := func(ttl *string) []schemas.ChatMessage {
		return []schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
				Type:         schemas.ChatContentBlockTypeText,
				Text:         schemas.Ptr("Say OK."),
				CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: ttl},
			}}},
		}}
	}
	markedToolResult := func(ttl *string) []schemas.ChatMessage {
		return []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("weather in Paris?")}},
			{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ToolCalls: []schemas.ChatAssistantMessageToolCall{{
					ID:       schemas.Ptr("toolu_paris"),
					Type:     schemas.Ptr(string(schemas.ChatToolTypeFunction)),
					Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_weather"), Arguments: `{"city":"Paris"}`},
				}},
			}},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("toolu_paris")},
				Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
					Type:         schemas.ChatContentBlockTypeText,
					Text:         schemas.Ptr("18C"),
					CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: ttl},
				}}},
			},
		}
	}
	countCachePoints := func(req *BedrockConverseRequest) int {
		n := 0
		for _, m := range req.Messages {
			for _, b := range m.Content {
				if b.CachePoint != nil {
					n++
				}
				if b.ToolResult != nil {
					for _, c := range b.ToolResult.Content {
						if c.CachePoint != nil {
							n++
						}
					}
				}
			}
		}
		return n
	}

	t.Run("explicit 5m marker on last block vs top-level 1h is a 400", func(t *testing.T) {
		_, err := convert(&oneHour, markedUser(nil))
		if err == nil || !providerUtils.IsInvalidRequestError(err) {
			t.Fatalf("expected an invalid-request error for the TTL conflict, got %v", err)
		}
	})

	t.Run("explicit 1h marker on last block vs top-level 1h is a no-op", func(t *testing.T) {
		out, err := convert(&oneHour, markedUser(&oneHour))
		if err != nil {
			t.Fatalf("matching TTLs must not error: %v", err)
		}
		if n := countCachePoints(out); n != 1 {
			t.Errorf("expected only the explicit cachePoint, got %d", n)
		}
	})

	t.Run("explicit 5m marker nested in a trailing tool result vs top-level 1h is a 400", func(t *testing.T) {
		_, err := convert(&oneHour, markedToolResult(nil))
		if err == nil || !providerUtils.IsInvalidRequestError(err) {
			t.Fatalf("expected an invalid-request error for the nested TTL conflict, got %v", err)
		}
	})

	t.Run("matching nested tool-result marker is a no-op", func(t *testing.T) {
		out, err := convert(nil, markedToolResult(nil))
		if err != nil {
			t.Fatalf("matching TTLs must not error: %v", err)
		}
		if n := countCachePoints(out); n != 1 {
			t.Errorf("expected only the explicit nested cachePoint, got %d", n)
		}
	})
}

// TestTopLevelCacheControlUnsupportedTTL pins the PR #8573 review finding on unsupported TTLs:
// an automatic marker asking for a retention Bedrock cannot honour (anything but "5m"/"1h") is a
// 400, as on the Claude API, instead of silently caching for the 5m default. Block-level markers
// keep normalizing through newBedrockCachePoint, and the supported values are unchanged.
func TestTopLevelCacheControlUnsupportedTTL(t *testing.T) {
	convert := func(top *schemas.CacheControl, blockTTL *string) (*BedrockConverseRequest, error) {
		user := schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Say OK.")}}
		if blockTTL != nil {
			user.Content = &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
				Type:         schemas.ChatContentBlockTypeText,
				Text:         schemas.Ptr("Say OK."),
				CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: blockTTL},
			}}}
		}
		req := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "eu.anthropic.claude-sonnet-5-5",
			Input:    []schemas.ChatMessage{user},
			Params:   &schemas.ChatParameters{CacheControl: top},
		}
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		return ToBedrockChatCompletionRequest(ctx, req)
	}
	ephemeral := func(ttl *string) *schemas.CacheControl {
		return &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: ttl}
	}

	t.Run("top-level 2h is a 400", func(t *testing.T) {
		_, err := convert(ephemeral(schemas.Ptr("2h")), nil)
		if err == nil || !providerUtils.IsInvalidRequestError(err) {
			t.Fatalf("expected an invalid-request error for ttl 2h, got %v", err)
		}
	})

	for _, ttl := range []*string{nil, schemas.Ptr(""), schemas.Ptr("5m"), schemas.Ptr("1h")} {
		name := "absent"
		if ttl != nil {
			name = "ttl " + strconv.Quote(*ttl)
		}
		t.Run("top-level "+name+" still gets a cachePoint", func(t *testing.T) {
			out, err := convert(ephemeral(ttl), nil)
			if err != nil {
				t.Fatalf("supported ttl must not error: %v", err)
			}
			last := out.Messages[len(out.Messages)-1].Content
			if len(last) < 2 || last[len(last)-1].CachePoint == nil {
				t.Fatalf("expected a trailing cachePoint, got %+v", last)
			}
		})
	}

	t.Run("block-level 2h keeps normalizing to the default", func(t *testing.T) {
		out, err := convert(nil, schemas.Ptr("2h"))
		if err != nil {
			t.Fatalf("block-level markers must keep normalizing, got %v", err)
		}
		last := out.Messages[len(out.Messages)-1].Content
		if len(last) < 2 || last[len(last)-1].CachePoint == nil || last[len(last)-1].CachePoint.TTL != nil {
			t.Fatalf("expected a default (no-ttl) cachePoint, got %+v", last)
		}
	})
}

// TestToBedrockChatCompletionRequest_ToolResultCacheControlBecomesSiblingCachePoint — a
// cache_control on a chat tool message's content block becomes one standalone cachePoint
// directly after that toolResult. Converse has no cachePoint member inside toolResult content
// and silently ignores one placed there, so nothing may be nested.
func TestToBedrockChatCompletionRequest_ToolResultCacheControlBecomesSiblingCachePoint(t *testing.T) {
	ttl1h, ttl5m := "1h", "5m"
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "anthropic.claude-sonnet-4-6",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("weather in paris and berlin?")},
			},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{
						{
							ID:       schemas.Ptr("toolu_paris"),
							Type:     schemas.Ptr(string(schemas.ChatToolTypeFunction)),
							Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_weather"), Arguments: `{"city":"Paris"}`},
						},
						{
							ID:       schemas.Ptr("toolu_berlin"),
							Type:     schemas.Ptr(string(schemas.ChatToolTypeFunction)),
							Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_weather"), Arguments: `{"city":"Berlin"}`},
						},
					},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("toolu_paris")},
				Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
					{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("18C"), CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: &ttl1h}},
					{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("sunny"), CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: &ttl5m}},
				}},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("toolu_berlin")},
				Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("15C")},
			},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToBedrockChatCompletionRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	last := result.Messages[len(result.Messages)-1]
	if last.Role != BedrockMessageRoleUser {
		t.Fatalf("expected the tool results in a trailing user message, got role %q", last.Role)
	}
	blocks := last.Content
	if len(blocks) != 3 {
		t.Fatalf("expected [toolResult, cachePoint, toolResult], got %d blocks: %+v", len(blocks), blocks)
	}
	if blocks[0].ToolResult == nil || blocks[0].ToolResult.ToolUseID != "toolu_paris" {
		t.Fatalf("block 0 must be the paris toolResult, got %+v", blocks[0])
	}
	for k, inner := range blocks[0].ToolResult.Content {
		if inner.CachePoint != nil {
			t.Errorf("toolResult content[%d] carries a nested cachePoint, which Converse ignores: %+v", k, inner)
		}
	}
	if len(blocks[0].ToolResult.Content) != 2 {
		t.Errorf("both paris text blocks must survive, got %+v", blocks[0].ToolResult.Content)
	}
	if blocks[1].CachePoint == nil {
		t.Fatalf("expected a cachePoint directly after the marked toolResult, got %+v", blocks[1])
	}
	if blocks[1].CachePoint.TTL == nil || *blocks[1].CachePoint.TTL != ttl5m {
		t.Errorf("one cachePoint carrying the last marker's 5m ttl expected, got %+v", blocks[1].CachePoint.TTL)
	}
	if blocks[2].ToolResult == nil || blocks[2].ToolResult.ToolUseID != "toolu_berlin" {
		t.Fatalf("block 2 must be the unmarked berlin toolResult with no cachePoint after it, got %+v", blocks[2])
	}
}

// A Chat Completions conversation that ends in a tool result marked with cache_control (Cursor's
// agent loop) goes through ToResponsesMessages before the Converse request is built. The marker has
// to come out as a cachePoint right after the toolResult; otherwise every agent step is billed in full.
func TestChatToolMessageCacheControlBecomesCachePointAfterToolResult(t *testing.T) {
	callID := "call_1"
	toolName := "read_file"
	question := "read the file"
	output := "file contents"
	chat := []schemas.ChatMessage{
		{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &question}},
		{
			Role: schemas.ChatMessageRoleAssistant,
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
				ID:       &callID,
				Type:     schemas.Ptr("function"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: "{}"},
			}}},
		},
		{
			Role:            schemas.ChatMessageRoleTool,
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: &callID},
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: &output, CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}},
			}},
		},
	}
	var items []schemas.ResponsesMessage
	for i := range chat {
		items = append(items, chat[i].ToResponsesMessages()...)
	}

	messages, _, err := ConvertBifrostMessagesToBedrockMessages(context.Background(), "anthropic.claude-sonnet-5", items, false)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	for _, msg := range messages {
		for i, block := range msg.Content {
			if block.ToolResult == nil {
				continue
			}
			if i+1 >= len(msg.Content) || msg.Content[i+1].CachePoint == nil {
				t.Fatalf("no cachePoint after the toolResult: %+v", msg.Content)
			}
			return
		}
	}
	t.Fatalf("no toolResult in the Converse messages: %+v", messages)
}

// TestBedrockPromptCacheBreakpointBecomesCachePoint pins that an OpenAI
// prompt_cache_breakpoint reaches Converse as a cachePoint on both request shapes.
func TestBedrockPromptCacheBreakpointBecomesCachePoint(t *testing.T) {
	breakpoint := &schemas.PromptCacheBreakpoint{Mode: schemas.Ptr("explicit"), TTL: schemas.Ptr("12h")}
	hasCachePoint := func(messages []BedrockMessage) bool {
		for _, m := range messages {
			for _, b := range m.Content {
				if b.CachePoint != nil {
					if b.CachePoint.TTL != nil {
						t.Errorf("a 12h breakpoint must fall back to the default lifetime, got ttl %q", *b.CachePoint.TTL)
					}
					return true
				}
			}
		}
		return false
	}

	t.Run("responses", func(t *testing.T) {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		result, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-sonnet-4-6",
			Input: []schemas.ResponsesMessage{{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
					Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("stable prefix"),
					PromptCacheBreakpoint: breakpoint,
				}}},
			}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !hasCachePoint(result.Messages) {
			t.Fatalf("expected a cachePoint for the breakpoint, got %+v", result.Messages)
		}
	})

	t.Run("chat", func(t *testing.T) {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		result, err := ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-sonnet-4-6",
			Input: []schemas.ChatMessage{{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
					Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("stable prefix"),
					PromptCacheBreakpoint: breakpoint,
				}}},
			}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !hasCachePoint(result.Messages) {
			t.Fatalf("expected a cachePoint for the breakpoint, got %+v", result.Messages)
		}
	})
}

// TestStripNonTextCachePoints pins the Nova rule: a message cachePoint survives only directly
// after a text block. Nova 400s on one after a toolResult or an image with "extraneous key
// [cachePoint] is not permitted".
func TestStripNonTextCachePoints(t *testing.T) {
	req := &BedrockConverseRequest{Messages: []BedrockMessage{{
		Role: BedrockMessageRoleUser,
		Content: []BedrockContentBlock{
			{Text: new("prefix")},
			{CachePoint: cachePoint()},
			{CachePoint: cachePoint()},
			{ToolResult: &BedrockToolResult{ToolUseID: "call_1", Content: []BedrockContentBlock{{Text: new("18C")}, {CachePoint: cachePoint()}}}},
			{CachePoint: cachePoint()},
			{Image: &BedrockImageSource{Format: "png"}},
			{CachePoint: cachePoint()},
		},
	}}}
	stripNonTextCachePoints(req)

	content := req.Messages[0].Content
	if len(content) != 4 || content[0].Text == nil || content[1].CachePoint == nil || content[2].ToolResult == nil || content[3].Image == nil {
		t.Fatalf("want [text cachePoint toolResult image], got %+v", content)
	}
	if inner := content[2].ToolResult.Content; len(inner) != 1 || inner[0].Text == nil {
		t.Errorf("a cachePoint nested in a toolResult must go too, got %+v", inner)
	}
}

// TestBedrockNovaCachePointsOnlyAfterText drives the chat and responses converters for Nova and
// Claude with breakpoints on text, an image and a tool result. Nova keeps only the text one;
// Claude keeps all three.
func TestBedrockNovaCachePointsOnlyAfterText(t *testing.T) {
	breakpoint := &schemas.PromptCacheBreakpoint{Mode: schemas.Ptr("explicit")}
	const png = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	countAfter := func(messages []BedrockMessage) (afterText, other int) {
		for _, m := range messages {
			for j, b := range m.Content {
				if b.CachePoint == nil {
					continue
				}
				if j > 0 && m.Content[j-1].Text != nil {
					afterText++
				} else {
					other++
				}
			}
		}
		return afterText, other
	}
	chatInput := []schemas.ChatMessage{
		{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeText, Text: new("stable prefix"), PromptCacheBreakpoint: breakpoint},
			{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: png}, PromptCacheBreakpoint: breakpoint},
		}}},
		{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
			ID: new("call_1"), Type: new("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: new("get_weather"), Arguments: "{}"},
		}}}},
		{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: new("call_1")},
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeText, Text: new("18C"), PromptCacheBreakpoint: breakpoint}}}},
	}
	responsesInput := []schemas.ResponsesMessage{
		{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: new("stable prefix"), PromptCacheBreakpoint: breakpoint},
			{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: new(png)}, PromptCacheBreakpoint: breakpoint},
		}}},
		{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("call_1"), Name: new("get_weather"), Arguments: new("{}")}},
		{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("call_1"),
			Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: new("18C"), PromptCacheBreakpoint: breakpoint},
			}}}},
	}

	for _, tc := range []struct {
		model            string
		afterText, other int
	}{
		{"amazon.nova-lite-v1:0", 1, 0},
		{"anthropic.claude-sonnet-4-6", 1, 2},
	} {
		t.Run("chat/"+tc.model, func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			result, err := ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: tc.model, Input: chatInput})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if afterText, other := countAfter(result.Messages); afterText != tc.afterText || other != tc.other {
				t.Errorf("cachePoints after text = %d, elsewhere = %d; want %d and %d", afterText, other, tc.afterText, tc.other)
			}
		})
		t.Run("responses/"+tc.model, func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			result, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: tc.model, Input: responsesInput})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if afterText, other := countAfter(result.Messages); afterText != tc.afterText || other != tc.other {
				t.Errorf("cachePoints after text = %d, elsewhere = %d; want %d and %d", afterText, other, tc.afterText, tc.other)
			}
		})
	}
}

// TestToBedrockChatCompletionRequest_MessageLevelCacheControlBecomesCachePoint — the
// AI SDK openai-compatible provider sets cache_control on the message object. Each
// one must still produce a cachePoint: after the system text and for the tool result.
// Nova takes no cachePoint after a toolResult, so it keeps only the system one.
func TestToBedrockChatCompletionRequest_MessageLevelCacheControlBecomesCachePoint(t *testing.T) {
	var input []schemas.ChatMessage
	if err := schemas.Unmarshal([]byte(`[
	  {"role":"system","content":"You are a coding agent.","cache_control":{"type":"ephemeral"}},
	  {"role":"user","content":"Create notes.txt"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"write","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":"Wrote notes.txt","cache_control":{"type":"ephemeral"}}
	]`), &input); err != nil {
		t.Fatalf("decode: %v", err)
	}

	var count func(blocks []BedrockContentBlock) int
	count = func(blocks []BedrockContentBlock) int {
		n := 0
		for _, b := range blocks {
			if b.CachePoint != nil {
				n++
			}
			if b.ToolResult != nil {
				n += count(b.ToolResult.Content)
			}
		}
		return n
	}

	for _, tc := range []struct {
		model         string
		messagePoints int
	}{
		{"anthropic.claude-sonnet-4-6", 1},
		{"amazon.nova-pro-v1:0", 0},
	} {
		t.Run(tc.model, func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			result, err := ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    tc.model,
				Input:    input,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			systemPoints := 0
			for _, s := range result.System {
				if s.CachePoint != nil {
					systemPoints++
				}
			}
			if systemPoints != 1 {
				t.Fatalf("expected one cachePoint after the system text, got %d: %+v", systemPoints, result.System)
			}

			messagePoints := 0
			for _, m := range result.Messages {
				messagePoints += count(m.Content)
			}
			if messagePoints != tc.messagePoints {
				t.Fatalf("expected %d cachePoint for the tool result, got %d: %+v", tc.messagePoints, messagePoints, result.Messages)
			}
		})
	}
}
