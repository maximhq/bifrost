package streaming

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func testResponsesAccumulator(tb testing.TB) *Accumulator {
	tb.Helper()
	acc := NewAccumulator(nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	tb.Cleanup(acc.Cleanup)
	return acc
}

func TestBedrockDocumentCitationsMultipleTextItems(t *testing.T) {
	state := bedrock.NewBedrockResponsesStreamState()
	state.Model = schemas.Ptr("global.anthropic.claude-haiku-5-5")
	var chunks []*ResponsesStreamChunk
	sequence := 0
	emit := func(event *bedrock.BedrockStreamEvent) {
		responses, err, _ := event.ToBifrostResponsesStream(sequence, state)
		require.Nil(t, err)
		for _, response := range responses {
			chunks = append(chunks, &ResponsesStreamChunk{ChunkIndex: sequence, StreamResponse: response})
			sequence++
		}
	}
	emit(&bedrock.BedrockStreamEvent{Role: schemas.Ptr("assistant")})
	for i, text := range []string{"Budget: $4.2M.", "Audit: March."} {
		emit(&bedrock.BedrockStreamEvent{ContentBlockIndex: schemas.Ptr(i), Delta: &bedrock.BedrockContentBlockDelta{
			Citation: &bedrock.BedrockCitation{
				Title:         schemas.Ptr("pack"),
				SourceContent: []bedrock.BedrockDocumentContentBlock{{Text: &text}},
				Location: bedrock.BedrockCitationLocation{DocumentChunk: &bedrock.BedrockDocumentCitationLocation{
					DocumentIndex: schemas.Ptr(0), Start: &i, End: schemas.Ptr(i + 1),
				}},
			},
		}})
		emit(&bedrock.BedrockStreamEvent{ContentBlockIndex: schemas.Ptr(i), Delta: &bedrock.BedrockContentBlockDelta{Text: &text}})
		emit(&bedrock.BedrockStreamEvent{ContentBlockIndex: schemas.Ptr(i), ContentBlockStop: true})
	}
	messages := BuildResponsesMessagesFromChunks(chunks)
	require.Len(t, messages, 2)
	for i, text := range []string{"Budget: $4.2M.", "Audit: March."} {
		require.Len(t, messages[i].Content.ContentBlocks, 1, "each output item has one content part at index zero")
		block := messages[i].Content.ContentBlocks[0]
		require.Equal(t, text, *block.Text)
		require.Len(t, block.Annotations, 1)
		require.Equal(t, i, *block.Annotations[0].StartBlockIndex)
	}
}

func TestDocumentCitationsCopyIsolation(t *testing.T) {
	annotation := schemas.ResponsesOutputMessageContentTextAnnotation{Type: "content_block_location", SourceContent: []string{"Budget: $4.2M."}}
	part := schemas.ResponsesMessageContentBlock{
		Type: schemas.ResponsesOutputMessageContentTypeText,
		ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
			Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{annotation},
		},
	}
	copiedPart := deepCopyResponsesMessageContentBlock(part)
	copiedPart.Annotations[0].SourceContent[0] = "changed"
	require.Equal(t, "Budget: $4.2M.", part.Annotations[0].SourceContent[0])
	original := &schemas.BifrostResponsesStreamResponse{Annotation: &annotation, BedrockContentBlockIndex: schemas.Ptr(1)}
	copiedEvent := deepCopyResponsesStreamResponse(original)
	copiedEvent.Annotation.SourceContent[0] = "changed"
	require.Equal(t, "Budget: $4.2M.", original.Annotation.SourceContent[0])
	require.NotNil(t, copiedEvent.BedrockContentBlockIndex)
	*copiedEvent.BedrockContentBlockIndex = 2
	require.Equal(t, 1, *original.BedrockContentBlockIndex)
}

// TestDeepCopyResponsesStreamResponseCopiesEventID pins that a copied chunk's resume cursor is its own.
func TestDeepCopyResponsesStreamResponseCopiesEventID(t *testing.T) {
	original := &schemas.BifrostResponsesStreamResponse{EventID: schemas.Ptr("e1")}
	copied := deepCopyResponsesStreamResponse(original)
	require.NotNil(t, copied.EventID)
	*copied.EventID = "e2"
	require.Equal(t, "e1", *original.EventID)
	require.Nil(t, deepCopyResponsesStreamResponse(&schemas.BifrostResponsesStreamResponse{}).EventID)
}

func TestDeepCopyResponsesMessageCopiesStructuredErrorPointers(t *testing.T) {
	original := schemas.ResponsesMessage{ResponsesToolMessage: &schemas.ResponsesToolMessage{Error: &schemas.ResponsesToolMessageError{
		ResponsesToolMessageErrorStruct: &schemas.ResponsesToolMessageErrorStruct{
			Type: "http_error", Code: schemas.Ptr(502), Message: schemas.Ptr("upstream failed"),
		},
	}}}

	copied := deepCopyResponsesMessage(original)
	originalError := original.ResponsesToolMessage.Error.ResponsesToolMessageErrorStruct
	copiedError := copied.ResponsesToolMessage.Error.ResponsesToolMessageErrorStruct
	require.NotNil(t, copiedError)
	require.NotSame(t, originalError, copiedError)
	require.NotSame(t, originalError.Code, copiedError.Code)
	require.NotSame(t, originalError.Message, copiedError.Message)

	*copiedError.Code = 503
	*copiedError.Message = "changed"
	require.Equal(t, 502, *originalError.Code)
	require.Equal(t, "upstream failed", *originalError.Message)
}

func TestStreamedImageGenerationActionRoundTrip(t *testing.T) {
	var item schemas.ResponsesMessage
	require.NoError(t, json.Unmarshal([]byte(`{"id":"ig_1","type":"image_generation_call","action":"generate","result":"image-data"}`), &item))

	messages := BuildResponsesMessagesFromChunks([]*ResponsesStreamChunk{{
		StreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemDone,
			Item: &item,
		},
	}})
	require.Len(t, messages, 1)
	encoded, err := json.Marshal(messages[0])
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"ig_1","type":"image_generation_call","action":"generate","result":"image-data"}`, string(encoded))

	copiedAction := messages[0].ResponsesToolMessage.Action.ResponsesToolCallActionStr
	require.NotNil(t, copiedAction)
	*copiedAction = "edit"
	require.Equal(t, "generate", *item.ResponsesToolMessage.Action.ResponsesToolCallActionStr)
}

func TestAccumulatedResponsesStreamPreservesServiceTierBeforeUsageOnlyChunk(t *testing.T) {
	acc := testResponsesAccumulator(t)
	requestID := "responses-service-tier"
	flex := schemas.BifrostServiceTierFlex

	require.NoError(t, acc.addResponsesStreamChunk(requestID, &ResponsesStreamChunk{
		ChunkIndex:  1,
		Timestamp:   time.Now(),
		ServiceTier: &flex,
	}, false))
	require.NoError(t, acc.addResponsesStreamChunk(requestID, &ResponsesStreamChunk{
		ChunkIndex: 2,
		Timestamp:  time.Now(),
		TokenUsage: &schemas.BifrostLLMUsage{TotalTokens: 1},
	}, true))

	data, err := acc.processAccumulatedResponsesStreamingChunks(requestID, nil, true)
	require.NoError(t, err)
	require.NotNil(t, data.ServiceTier)
	require.Equal(t, schemas.BifrostServiceTierFlex, *data.ServiceTier)
}

// TestBuildResponsesMessageConcatenatesTextDeltas verifies that many streamed
// text deltas are joined in order. This is the path that previously accumulated
// via O(n²) `*Text += delta`; the builder rewrite must produce identical bytes.
func TestBuildResponsesMessageConcatenatesTextDeltas(t *testing.T) {
	acc := testResponsesAccumulator(t)
	ci := 0
	var want strings.Builder
	var chunks []*ResponsesStreamChunk
	for i := 0; i < 500; i++ {
		d := fmt.Sprintf("tok%d ", i)
		want.WriteString(d)
		chunks = append(chunks, &ResponsesStreamChunk{
			ChunkIndex: i,
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
				Delta:        schemas.Ptr(d),
				ContentIndex: &ci,
			},
		})
	}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	if len(msgs) != 1 {
		t.Fatalf("want 1 message, got %d", len(msgs))
	}
	got := msgs[0].Content.ContentBlocks[0].Text
	if got == nil {
		t.Fatal("text block is nil")
	}
	if *got != want.String() {
		t.Fatalf("text mismatch:\n got %q\nwant %q", *got, want.String())
	}
}

// TestBuildResponsesMessageRoutesParallelToolArgs verifies that interleaved
// function-call argument deltas are routed to the correct item by ItemID and
// concatenated independently.
func TestBuildResponsesMessageRoutesParallelToolArgs(t *testing.T) {
	acc := testResponsesAccumulator(t)
	item := func(id string) *ResponsesStreamChunk {
		return &ResponsesStreamChunk{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
				Item: &schemas.ResponsesMessage{ID: schemas.Ptr(id)},
			},
		}
	}
	argDelta := func(id, delta string) *ResponsesStreamChunk {
		return &ResponsesStreamChunk{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:   schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
				ItemID: schemas.Ptr(id),
				Delta:  schemas.Ptr(delta),
			},
		}
	}
	chunks := []*ResponsesStreamChunk{
		item("call_a"), item("call_b"),
		argDelta("call_a", `{"x":`), argDelta("call_b", `{"y":`),
		argDelta("call_a", `1}`), argDelta("call_b", `2}`),
	}
	for i, c := range chunks {
		c.ChunkIndex = i
	}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	gotArgs := map[string]string{}
	for _, m := range msgs {
		if m.ID != nil && m.ResponsesToolMessage != nil && m.ResponsesToolMessage.Arguments != nil {
			gotArgs[*m.ID] = *m.ResponsesToolMessage.Arguments
		}
	}
	if gotArgs["call_a"] != `{"x":1}` {
		t.Errorf("call_a args: got %q, want %q", gotArgs["call_a"], `{"x":1}`)
	}
	if gotArgs["call_b"] != `{"y":2}` {
		t.Errorf("call_b args: got %q, want %q", gotArgs["call_b"], `{"y":2}`)
	}
}

func TestDeepCopyResponsesStreamResponseCopiesToolCaller(t *testing.T) {
	original := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeOutputItemDone,
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr("srvtoolu_fetch"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeWebFetchCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("srvtoolu_fetch"),
				Caller: &schemas.ResponsesToolCaller{
					Type:   "code_execution_20260120",
					ToolID: schemas.Ptr("srvtoolu_code"),
				},
			},
		},
	}

	copied := deepCopyResponsesStreamResponse(original)
	if copied == nil || copied.Item == nil || copied.Item.ResponsesToolMessage == nil || copied.Item.ResponsesToolMessage.Caller == nil {
		t.Fatalf("expected caller to be copied, got %#v", copied)
	}
	if copied.Item.ResponsesToolMessage.Caller == original.Item.ResponsesToolMessage.Caller {
		t.Fatal("caller pointer was aliased")
	}
	if got := copied.Item.ResponsesToolMessage.Caller.Type; got != "code_execution_20260120" {
		t.Fatalf("caller type = %q", got)
	}
	if copied.Item.ResponsesToolMessage.Caller.ToolID == nil || *copied.Item.ResponsesToolMessage.Caller.ToolID != "srvtoolu_code" {
		t.Fatalf("caller tool id not preserved: %#v", copied.Item.ResponsesToolMessage.Caller)
	}
	if copied.Item.ResponsesToolMessage.Caller.ToolID == original.Item.ResponsesToolMessage.Caller.ToolID {
		t.Fatal("caller tool id pointer was aliased")
	}
}

func TestDeepCopyResponsesStreamResponseCopiesAsync(t *testing.T) {
	original := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeOutputItemDone,
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr("fc_1"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("call_1"),
				Async:  new(true),
			},
		},
	}

	copied := deepCopyResponsesStreamResponse(original)
	require.NotNil(t, copied.Item.ResponsesToolMessage.Async)
	require.True(t, *copied.Item.ResponsesToolMessage.Async)
	require.NotSame(t, original.Item.ResponsesToolMessage.Async, copied.Item.ResponsesToolMessage.Async)
}

// TestBuildResponsesMessageAccumulatesReasoningSummary verifies reasoning
// summary deltas (no content index) concatenate into a single summary entry.
func TestBuildResponsesMessageAccumulatesReasoningSummary(t *testing.T) {
	acc := testResponsesAccumulator(t)
	parts := []string{"Let me ", "think ", "step by step."}
	var chunks []*ResponsesStreamChunk
	for i, p := range parts {
		chunks = append(chunks, &ResponsesStreamChunk{
			ChunkIndex: i,
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:   schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
				ItemID: schemas.Ptr("reason_1"),
				Delta:  schemas.Ptr(p),
			},
		})
	}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	if len(msgs) != 1 || msgs[0].ResponsesReasoning == nil || len(msgs[0].ResponsesReasoning.Summary) != 1 {
		t.Fatalf("unexpected reasoning shape: %+v", msgs)
	}
	if got := msgs[0].ResponsesReasoning.Summary[0].Text; got != "Let me think step by step." {
		t.Fatalf("summary mismatch: got %q", got)
	}
}

// TestBuildResponsesMessageAccumulatesAnnotations verifies that streamed
// output_text.annotation.added events (citations) are folded into the
// accumulated message. Providers emit these during a streamed responses call
// (e.g. Anthropic citations_delta -> convertAnthropicCitationToAnnotation) and
// the non-stream path preserves them on
// ResponsesOutputMessageContentText.Annotations, so the accumulated message
// (which feeds logging, observability, and cache) must too.
func TestBuildResponsesMessageAccumulatesAnnotations(t *testing.T) {
	acc := testResponsesAccumulator(t)
	ci := 0
	itemID := "msg_1"
	chunks := []*ResponsesStreamChunk{
		{
			ChunkIndex: 0,
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
				Item: &schemas.ResponsesMessage{ID: schemas.Ptr(itemID)},
			},
		},
		{
			ChunkIndex: 1,
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
				Delta:        schemas.Ptr("The capital of France is Paris."),
				ContentIndex: &ci,
			},
		},
		{
			ChunkIndex: 2,
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:         schemas.ResponsesStreamResponseTypeOutputTextAnnotationAdded,
				ItemID:       schemas.Ptr(itemID),
				ContentIndex: &ci,
				Annotation: &schemas.ResponsesOutputMessageContentTextAnnotation{
					Type:  "url_citation",
					URL:   schemas.Ptr("https://example.com/paris"),
					Title: schemas.Ptr("Paris"),
				},
			},
		},
	}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	if len(msgs) != 1 {
		t.Fatalf("want 1 message, got %d", len(msgs))
	}
	if msgs[0].Content == nil || len(msgs[0].Content.ContentBlocks) == 0 {
		t.Fatalf("want a content block, got %+v", msgs[0].Content)
	}
	block := msgs[0].Content.ContentBlocks[0]
	// Text delta must still be preserved alongside the annotation.
	if block.Text == nil || *block.Text != "The capital of France is Paris." {
		t.Fatalf("text not preserved: %+v", block.Text)
	}
	if block.ResponsesOutputMessageContentText == nil {
		t.Fatal("want ResponsesOutputMessageContentText, got nil")
	}
	ann := block.ResponsesOutputMessageContentText.Annotations
	if len(ann) != 1 {
		t.Fatalf("want 1 annotation, got %d", len(ann))
	}
	if ann[0].Type != "url_citation" || ann[0].URL == nil || *ann[0].URL != "https://example.com/paris" {
		t.Fatalf("annotation not preserved: %+v", ann[0])
	}

	// Idempotent under the multi-plugin rebuild (this build runs once per plugin
	// post-hook): a second build over the same chunks must yield the same single
	// annotation, not a doubled one.
	msgs2 := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	if len(msgs2) != 1 || msgs2[0].Content == nil || len(msgs2[0].Content.ContentBlocks) == 0 ||
		msgs2[0].Content.ContentBlocks[0].ResponsesOutputMessageContentText == nil ||
		len(msgs2[0].Content.ContentBlocks[0].ResponsesOutputMessageContentText.Annotations) != 1 {
		t.Fatalf("second build not idempotent: %+v", msgs2)
	}
}

// TestBuildResponsesMessageAccumulatesAnnotationsWithoutItemID covers the
// fallback path used by providers that emit output_text.annotation.added
// without an ItemID (e.g. Cohere): the annotation attaches to the most recent
// message, mirroring how text deltas without an ItemID are routed.
func TestBuildResponsesMessageAccumulatesAnnotationsWithoutItemID(t *testing.T) {
	acc := testResponsesAccumulator(t)
	ci := 0
	chunks := []*ResponsesStreamChunk{
		{
			ChunkIndex: 0,
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
				Delta:        schemas.Ptr("Grounded answer."),
				ContentIndex: &ci,
			},
		},
		{
			ChunkIndex: 1,
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:         schemas.ResponsesStreamResponseTypeOutputTextAnnotationAdded,
				ContentIndex: &ci, // no ItemID -> route to the most recent message
				Annotation: &schemas.ResponsesOutputMessageContentTextAnnotation{
					Type: "url_citation",
					URL:  schemas.Ptr("https://example.org/source"),
				},
			},
		},
	}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	if len(msgs) != 1 || msgs[0].Content == nil || len(msgs[0].Content.ContentBlocks) == 0 {
		t.Fatalf("unexpected message shape: %+v", msgs)
	}
	block := msgs[0].Content.ContentBlocks[0]
	if block.ResponsesOutputMessageContentText == nil || len(block.ResponsesOutputMessageContentText.Annotations) != 1 {
		t.Fatalf("want 1 annotation on the last message, got %+v", block.ResponsesOutputMessageContentText)
	}
	if got := block.ResponsesOutputMessageContentText.Annotations[0].URL; got == nil || *got != "https://example.org/source" {
		t.Fatalf("annotation URL not preserved: %+v", got)
	}
}

// TestForceCleanupStreamAccumulatorReapsRegardlessOfRefcount is the Tier-1 leak
// guard: it reproduces a stream that ended without its per-plugin refcount being
// driven to zero (e.g. a client abort, or multiple plugins that each Create but
// not all Cleanup) and asserts the finalizer's force-reap still frees it.
func TestForceCleanupStreamAccumulatorReapsRegardlessOfRefcount(t *testing.T) {
	acc := testResponsesAccumulator(t)

	const requestID = "force-reap-test"
	// Simulate two independent plugins each taking a hold (logging + maxim).
	acc.CreateStreamAccumulator(requestID, time.Now())
	acc.CreateStreamAccumulator(requestID, time.Now())

	// Accumulate a chunk so the accumulator holds real data.
	ci := 0
	chunk := acc.getResponsesStreamChunk()
	chunk.ChunkIndex = 0
	chunk.StreamResponse = &schemas.BifrostResponsesStreamResponse{
		Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
		Delta:        schemas.Ptr("hello"),
		ContentIndex: &ci,
	}
	if err := acc.addResponsesStreamChunk(requestID, chunk, false); err != nil {
		t.Fatalf("addResponsesStreamChunk: %v", err)
	}

	// A single refcount-based cleanup must NOT reap (refcount went 2 -> 1).
	_ = acc.CleanupStreamAccumulator(requestID)
	if _, ok := acc.streamAccumulators.Load(requestID); !ok {
		t.Fatal("accumulator was reaped by a single refcount cleanup despite refcount > 0")
	}

	// The end-of-stream finalizer force-reaps regardless of the remaining hold.
	acc.ForceCleanupStreamAccumulator(requestID)
	if _, ok := acc.streamAccumulators.Load(requestID); ok {
		t.Fatal("accumulator survived ForceCleanupStreamAccumulator")
	}

	// Idempotent: calling again after the entry is gone must not panic.
	acc.ForceCleanupStreamAccumulator(requestID)
}

// BenchmarkBuildResponsesMessageTextDeltas guards against regressing back to
// O(n²) accumulation. allocs/op and B/op should scale ~linearly with the chunk
// count, not quadratically.
func BenchmarkBuildResponsesMessageTextDeltas(b *testing.B) {
	acc := testResponsesAccumulator(b)
	ci := 0
	const n = 2000
	chunks := make([]*ResponsesStreamChunk, n)
	for i := 0; i < n; i++ {
		chunks[i] = &ResponsesStreamChunk{
			ChunkIndex: i,
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
				Delta:        schemas.Ptr("hello world "),
				ContentIndex: &ci,
			},
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	}
}

// BenchmarkDeepCopyResponsesMessageFunctionCall measures copying a function call, without and with
// encrypted_function_args.
func BenchmarkDeepCopyResponsesMessageFunctionCall(b *testing.B) {
	call := func(encryptedArgs *[]string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: new(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: new("call_1"), Name: new("spawn_agent"), Namespace: new("collaboration"),
				Arguments: new(`{"message":"Fix the login test"}`), EncryptedFunctionArgs: encryptedArgs,
			},
		}
	}
	for _, c := range []struct {
		name string
		msg  schemas.ResponsesMessage
	}{
		{"function_call", call(nil)},
		{"function_call_plaintext_args", call(new([]string{}))},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = deepCopyResponsesMessage(c.msg)
			}
		})
	}
}

// TestDeepCopyResponsesStreamResponsePreservesAllFields guards the deep-copy
// helper against silently dropping fields that survive unmarshal/WithDefaults.
// Covers the fields introduced in PR #3528 (Phase, SummaryIndex, Obfuscation)
// plus the latent leaks the same PR incidentally fixed (Status, Signature).
func TestDeepCopyResponsesStreamResponsePreservesAllFields(t *testing.T) {
	original := &schemas.BifrostResponsesStreamResponse{
		Type:           schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
		SequenceNumber: 4,
		SummaryIndex:   schemas.Ptr(2),
		Signature:      schemas.Ptr("sig-xyz"),
		Obfuscation:    schemas.Ptr("opaque-padding"),
		Item: &schemas.ResponsesMessage{
			ID:     schemas.Ptr("msg_123"),
			Status: schemas.Ptr("in_progress"),
			Phase:  schemas.Ptr("final_answer"),
		},
	}

	copied := deepCopyResponsesStreamResponse(original)
	if copied == nil {
		t.Fatal("expected non-nil deep copy")
	}

	// Value equality on the new + latent-leak fields.
	if got := copied.SummaryIndex; got == nil || *got != 2 {
		t.Errorf("SummaryIndex: want 2, got %#v", got)
	}
	if got := copied.Signature; got == nil || *got != "sig-xyz" {
		t.Errorf("Signature: want %q, got %#v", "sig-xyz", got)
	}
	if got := copied.Obfuscation; got == nil || *got != "opaque-padding" {
		t.Errorf("Obfuscation: want %q, got %#v", "opaque-padding", got)
	}
	if got := copied.Item.Status; got == nil || *got != "in_progress" {
		t.Errorf("Item.Status: want %q, got %#v", "in_progress", got)
	}
	if got := copied.Item.Phase; got == nil || *got != "final_answer" {
		t.Errorf("Item.Phase: want %q, got %#v", "final_answer", got)
	}

	// Independence: mutating the original's pointees must not mutate the copy.
	*original.SummaryIndex = 99
	*original.Signature = "mutated"
	*original.Obfuscation = "mutated"
	*original.Item.Status = "mutated"
	*original.Item.Phase = "mutated"

	if *copied.SummaryIndex != 2 {
		t.Errorf("SummaryIndex aliased original: got %d", *copied.SummaryIndex)
	}
	if *copied.Signature != "sig-xyz" {
		t.Errorf("Signature aliased original: got %q", *copied.Signature)
	}
	if *copied.Obfuscation != "opaque-padding" {
		t.Errorf("Obfuscation aliased original: got %q", *copied.Obfuscation)
	}
	if *copied.Item.Status != "in_progress" {
		t.Errorf("Item.Status aliased original: got %q", *copied.Item.Status)
	}
	if *copied.Item.Phase != "final_answer" {
		t.Errorf("Item.Phase aliased original: got %q", *copied.Item.Phase)
	}
}

// TestBuildResponsesMessageKeepsServerToolPayloadFromItemDone verifies that a server-side
// tool item keeps the payload that only arrives on output_item.done. output_item.added is a
// bare shell for these items, so dropping the done event loses the search queries entirely.
func TestBuildResponsesMessageKeepsServerToolPayloadFromItemDone(t *testing.T) {
	acc := testResponsesAccumulator(t)
	queries := []string{"positive good news August 24 2026", "site:apnews.com positive news"}
	chunks := []*ResponsesStreamChunk{
		{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
				Item: &schemas.ResponsesMessage{
					ID:     schemas.Ptr("ws_1"),
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					Status: schemas.Ptr("in_progress"),
				},
			},
		},
		{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemDone,
				Item: &schemas.ResponsesMessage{
					ID:     schemas.Ptr("ws_1"),
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
								Type:    "search",
								Query:   schemas.Ptr(queries[0]),
								Queries: queries,
							},
						},
					},
				},
			},
		},
	}
	for i, c := range chunks {
		c.ChunkIndex = i
	}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].Status)
	require.Equal(t, "completed", *msgs[0].Status)
	require.NotNil(t, msgs[0].ResponsesToolMessage)
	require.NotNil(t, msgs[0].ResponsesToolMessage.Action)
	require.NotNil(t, msgs[0].ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction)
	require.Equal(t, queries, msgs[0].ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Queries)
}

// TestBuildResponsesMessageItemDoneKeepsStreamedText verifies that adopting the done event does
// not clobber content that arrived as deltas: the assembled text wins, the final status is taken.
func TestBuildResponsesMessageItemDoneKeepsStreamedText(t *testing.T) {
	acc := testResponsesAccumulator(t)
	chunks := []*ResponsesStreamChunk{
		{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
				Item: &schemas.ResponsesMessage{
					ID:     schemas.Ptr("msg_1"),
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Status: schemas.Ptr("in_progress"),
				},
			},
		},
		{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
				ItemID:       schemas.Ptr("msg_1"),
				ContentIndex: schemas.Ptr(0),
				Delta:        schemas.Ptr("hello "),
			},
		},
		{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
				ItemID:       schemas.Ptr("msg_1"),
				ContentIndex: schemas.Ptr(0),
				Delta:        schemas.Ptr("world"),
			},
		},
		{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemDone,
				Item: &schemas.ResponsesMessage{
					ID:     schemas.Ptr("msg_1"),
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Status: schemas.Ptr("completed"),
				},
			},
		},
	}
	for i, c := range chunks {
		c.ChunkIndex = i
	}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].Status)
	require.Equal(t, "completed", *msgs[0].Status)
	require.NotNil(t, msgs[0].Content)
	require.Len(t, msgs[0].Content.ContentBlocks, 1)
	require.NotNil(t, msgs[0].Content.ContentBlocks[0].Text)
	require.Equal(t, "hello world", *msgs[0].Content.ContentBlocks[0].Text)
}

// Only output_item.done carries a custom_tool_call's `input`, so the accumulator
// must take that item wholesale.
func TestBuildResponsesMessagePreservesCustomToolCallInput(t *testing.T) {
	acc := testResponsesAccumulator(t)
	const input = `{"cmd":"whoami","max_output_tokens":1000}`

	shell := schemas.ResponsesMessage{
		ID:   schemas.Ptr("ctc_1"),
		Type: schemas.Ptr(schemas.ResponsesMessageTypeCustomToolCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: schemas.Ptr("call_1"),
			Name:   schemas.Ptr("exec_command"),
		},
	}
	complete := shell
	complete.ResponsesToolMessage = &schemas.ResponsesToolMessage{
		CallID:                  schemas.Ptr("call_1"),
		Name:                    schemas.Ptr("exec_command"),
		ResponsesCustomToolCall: &schemas.ResponsesCustomToolCall{Input: input},
	}

	chunks := []*ResponsesStreamChunk{
		{ChunkIndex: 0, StreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: &shell}},
		{ChunkIndex: 1, StreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type:   schemas.ResponsesStreamResponseTypeCustomToolCallInputDelta,
			ItemID: schemas.Ptr("ctc_1"), Delta: schemas.Ptr(`{"cmd":"who`)}},
		{ChunkIndex: 2, StreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type:   schemas.ResponsesStreamResponseTypeCustomToolCallInputDone,
			ItemID: schemas.Ptr("ctc_1"), Input: schemas.Ptr(input)}},
		{ChunkIndex: 3, StreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemDone, Item: &complete}},
	}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	if len(msgs) != 1 {
		t.Fatalf("want 1 message, got %d: %+v", len(msgs), msgs)
	}
	tm := msgs[0].ResponsesToolMessage
	if tm == nil || tm.ResponsesCustomToolCall == nil {
		t.Fatalf("custom tool call lost: %+v", msgs[0])
	}
	if tm.ResponsesCustomToolCall.Input != input {
		t.Fatalf("input = %q, want %q", tm.ResponsesCustomToolCall.Input, input)
	}
}

// TestBuildResponsesMessageKeepsShellCallPayload covers a streamed shell turn.
// The item deep copy lists every action variant by hand, so a missing shell
// branch left the assembled log row with an empty action and no commands.
func TestBuildResponsesMessageKeepsShellCallPayload(t *testing.T) {
	acc := testResponsesAccumulator(t)
	chunks := []*ResponsesStreamChunk{
		{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
				Item: &schemas.ResponsesMessage{
					ID:     schemas.Ptr("shc_1"),
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeShellCall),
					Status: schemas.Ptr("in_progress"),
				},
			},
		},
		{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:         schemas.ResponsesStreamResponseTypeShellCallCommandDone,
				Command:      schemas.Ptr("ls -la"),
				CommandIndex: schemas.Ptr(0),
			},
		},
		{
			StreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemDone,
				Item: &schemas.ResponsesMessage{
					ID:     schemas.Ptr("shc_1"),
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeShellCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("call_1"),
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesShellToolCallAction: &schemas.ResponsesShellToolCallAction{
								Commands:  []string{"ls -la"},
								TimeoutMS: schemas.Ptr(5000),
							},
						},
						CreatedBy: schemas.Ptr("asst_1"),
						ResponsesShellCall: &schemas.ResponsesShellCall{
							Environment: &schemas.ResponsesShellCallEnvironment{
								Type:        "container_reference",
								ContainerID: schemas.Ptr("cntr_1"),
							},
						},
					},
				},
			},
		},
	}
	for i, c := range chunks {
		c.ChunkIndex = i
	}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].ResponsesToolMessage)
	action := msgs[0].ResponsesToolMessage.Action
	require.NotNil(t, action)
	require.NotNil(t, action.ResponsesShellToolCallAction)
	require.Equal(t, []string{"ls -la"}, action.ResponsesShellToolCallAction.Commands)
	require.Equal(t, 5000, *action.ResponsesShellToolCallAction.TimeoutMS)

	// The action must marshal — an empty action struct errors, which used to fail
	// the whole log write for a streamed shell call.
	_, err := schemas.Marshal(msgs[0])
	require.NoError(t, err)

	shellCall := msgs[0].ResponsesToolMessage.ResponsesShellCall
	require.NotNil(t, shellCall)
	require.NotNil(t, shellCall.Environment)
	require.Equal(t, "cntr_1", *shellCall.Environment.ContainerID)
	require.Equal(t, "asst_1", *msgs[0].ResponsesToolMessage.CreatedBy)
}

// TestBuildResponsesMessageKeepsShellCallOutput checks the client-sent output
// items survive accumulation with their outcomes.
func TestBuildResponsesMessageKeepsShellCallOutput(t *testing.T) {
	acc := testResponsesAccumulator(t)
	chunks := []*ResponsesStreamChunk{{
		ChunkIndex: 0,
		StreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemDone,
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("shco_1"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeShellCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_1"),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesShellCallOutput: []schemas.ResponsesShellCallOutputContent{{
							Stdout:  "hello\n",
							Outcome: schemas.ResponsesShellCallOutcome{Type: "exit", ExitCode: schemas.Ptr(0)},
						}},
					},
					ResponsesShellCall: &schemas.ResponsesShellCall{MaxOutputLength: schemas.Ptr(1000)},
				},
			},
		},
	}}

	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	require.Len(t, msgs, 1)
	output := msgs[0].ResponsesToolMessage.Output
	require.NotNil(t, output)
	require.Len(t, output.ResponsesShellCallOutput, 1)
	require.Equal(t, "hello\n", output.ResponsesShellCallOutput[0].Stdout)
	require.Equal(t, 0, *output.ResponsesShellCallOutput[0].Outcome.ExitCode)
	require.Equal(t, 1000, *msgs[0].ResponsesToolMessage.ResponsesShellCall.MaxOutputLength)
}

// TestResponsesStreamRetainsStopReason reproduces a synthetic refusal followed by a metadata-only terminal chunk.
func TestResponsesStreamRetainsStopReason(t *testing.T) {
	for _, reason := range []string{"refusal", "content_filter", "stop", "future_reason"} {
		t.Run(reason, func(t *testing.T) {
			acc := testResponsesAccumulator(t)
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			ctx.SetValue(schemas.BifrostContextKeyAccumulatorID, "stop-"+reason)
			response := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
				Response: &schemas.BifrostResponsesResponse{StopReason: schemas.Ptr(reason)},
			}}
			_, err := acc.processResponsesStreamingResponse(ctx, response, nil)
			require.NoError(t, err)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			tail := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}
			tail.ResponsesStreamResponse.ExtraFields.ChunkIndex = 1
			got, err := acc.processResponsesStreamingResponse(ctx, tail, nil)
			require.NoError(t, err)
			require.NotNil(t, got.Data.FinishReason)
			require.Equal(t, reason, *got.Data.FinishReason)
		})
	}
}

// The accumulated responses response must keep why the model stopped, not only the output.
func TestResponsesStreamRetainsStopSequenceAndStopDetails(t *testing.T) {
	acc := testResponsesAccumulator(t)
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	ctx.SetValue(schemas.BifrostContextKeyAccumulatorID, "stop-sequence")
	details := &schemas.ResponsesStopDetails{Type: "refusal", Category: schemas.Ptr("cyber")}
	completed := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			StopReason:   schemas.Ptr("stop"),
			StopSequence: schemas.Ptr("5"),
			StopDetails:  details,
		},
	}}
	_, err := acc.processResponsesStreamingResponse(ctx, completed, nil)
	require.NoError(t, err)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	tail := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}
	tail.ResponsesStreamResponse.ExtraFields.ChunkIndex = 1
	got, err := acc.processResponsesStreamingResponse(ctx, tail, nil)
	require.NoError(t, err)

	resp := got.ToBifrostResponse()
	require.NotNil(t, resp.ResponsesResponse)
	require.NotNil(t, resp.ResponsesResponse.StopReason)
	require.Equal(t, "stop", *resp.ResponsesResponse.StopReason)
	require.NotNil(t, resp.ResponsesResponse.StopSequence)
	require.Equal(t, "5", *resp.ResponsesResponse.StopSequence)
	require.Equal(t, details, resp.ResponsesResponse.StopDetails)
}

// TestAccumulatedResponsesStreamKeepsRawResponseFormat verifies the joined raw keeps the format its events declared,
// so an event without a declaration (a synthetic tail) does not clear it.
func TestAccumulatedResponsesStreamKeepsRawResponseFormat(t *testing.T) {
	acc := testResponsesAccumulator(t)
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	ctx.SetValue(schemas.BifrostContextKeyAccumulatorID, "responses-raw-format")
	declared := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: schemas.Ptr("Hello"), ContentIndex: schemas.Ptr(0),
	}}
	declared.ResponsesStreamResponse.ExtraFields.RawResponse = `{"type":"response.output_text.delta","delta":"Hello"}`
	declared.ResponsesStreamResponse.ExtraFields.RawResponseFormat = schemas.RawResponseFormatOpenAIResponsesStreamEvent
	_, err := acc.processResponsesStreamingResponse(ctx, declared, nil)
	require.NoError(t, err)

	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	tail := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}
	tail.ResponsesStreamResponse.ExtraFields.ChunkIndex = 1
	tail.ResponsesStreamResponse.ExtraFields.RawResponse = `{"type":"response.completed"}`
	got, err := acc.processResponsesStreamingResponse(ctx, tail, nil)

	require.NoError(t, err)
	require.NotNil(t, got.Data.RawResponse)
	require.Equal(t, `{"type":"response.output_text.delta","delta":"Hello"}`+"\n\n"+`{"type":"response.completed"}`, *got.Data.RawResponse)
	require.Equal(t, schemas.RawResponseFormatOpenAIResponsesStreamEvent, got.Data.RawResponseFormat)
}

// TestBuildResponsesMessagesFromChunksWithoutAccumulator pins the exported builder used to rebuild
// recorded streams outside a live Accumulator: it must sort out-of-order chunks itself and match
// what the Accumulator method produces for the same input.
func TestBuildResponsesMessagesFromChunksWithoutAccumulator(t *testing.T) {
	ci := 0
	makeChunks := func() []*ResponsesStreamChunk {
		return []*ResponsesStreamChunk{
			{ChunkIndex: 2, StreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: schemas.Ptr("world"), ContentIndex: &ci}},
			{ChunkIndex: 0, StreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: schemas.Ptr("hello"), ContentIndex: &ci}},
			{ChunkIndex: 1, StreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: schemas.Ptr(", "), ContentIndex: &ci}},
		}
	}

	msgs := BuildResponsesMessagesFromChunks(makeChunks())
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].Content)
	require.NotEmpty(t, msgs[0].Content.ContentBlocks)
	require.NotNil(t, msgs[0].Content.ContentBlocks[0].Text)
	require.Equal(t, "hello, world", *msgs[0].Content.ContentBlocks[0].Text)

	viaAccumulator := testResponsesAccumulator(t).buildCompleteMessageFromResponsesStreamChunks(makeChunks())
	require.Equal(t, viaAccumulator, msgs)
}

func TestPassthroughStreamCarriesServiceTierFromUsage(t *testing.T) {
	acc := testResponsesAccumulator(t)
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	ctx.SetValue(schemas.BifrostContextKeyAccumulatorID, "passthrough-service-tier")
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	tier := schemas.BifrostServiceTierDefault

	processed, err := acc.processPassthroughStreamingResponse(ctx, &schemas.BifrostResponse{
		PassthroughResponse: &schemas.BifrostPassthroughResponse{
			StatusCode: 200,
			PassthroughUsage: &schemas.BifrostPassthroughUsage{
				LLMUsage:    &schemas.BifrostLLMUsage{TotalTokens: 10},
				ServiceTier: &tier,
			},
		},
	}, nil)
	require.NoError(t, err)
	require.NotNil(t, processed.Data)
	require.NotNil(t, processed.Data.ServiceTier)
	require.Equal(t, schemas.BifrostServiceTierDefault, *processed.Data.ServiceTier)
}

// TestBuildResponsesMessageKeepsStreamedMedia pins that an answer's media, which has no delta event, is kept
// beside the text that streamed, and is not repeated when the item already holds it.
func TestBuildResponsesMessageKeepsStreamedMedia(t *testing.T) {
	media := schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr("data:image/png;base64,QQ==")}}
	text := schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("hi")}
	item := func(status string, blocks ...schemas.ResponsesMessageContentBlock) *schemas.ResponsesMessage {
		return &schemas.ResponsesMessage{ID: schemas.Ptr("msg_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant), Status: &status, Content: &schemas.ResponsesMessageContent{ContentBlocks: blocks}}
	}
	chunk := func(i int, resp *schemas.BifrostResponsesStreamResponse) *ResponsesStreamChunk {
		return &ResponsesStreamChunk{ChunkIndex: i, StreamResponse: resp}
	}
	zero := 0
	messages := testResponsesAccumulator(t).buildCompleteMessageFromResponsesStreamChunks([]*ResponsesStreamChunk{
		chunk(0, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: &zero, Item: item("in_progress")}),
		chunk(1, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeContentPartAdded, OutputIndex: &zero, ContentIndex: &zero, ItemID: schemas.Ptr("msg_1"), Part: &schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("")}}),
		chunk(2, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: &zero, ContentIndex: &zero, ItemID: schemas.Ptr("msg_1"), Delta: schemas.Ptr("hi")}),
		chunk(3, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: &zero, Item: item("completed", text, media)}),
		chunk(4, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: &zero, Item: item("completed", text, media)}),
	})
	if len(messages) != 1 || messages[0].Content == nil || len(messages[0].Content.ContentBlocks) != 2 {
		t.Fatalf("messages = %+v", messages)
	}
	if blocks := messages[0].Content.ContentBlocks; *blocks[0].Text != "hi" || blocks[1].ResponsesInputMessageContentBlockImage == nil {
		t.Errorf("want the text and its image, got %+v", blocks)
	}
}

// TestBuildResponsesMessageMediaOrder pins that an answer's media keeps its place among the text that streamed,
// whichever came first, and is not shared with the chunk it came on.
func TestBuildResponsesMessageMediaOrder(t *testing.T) {
	image := schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr("data:image/png;base64,QQ==")}}
	text := schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("hi")}
	item := func(status string, blocks ...schemas.ResponsesMessageContentBlock) *schemas.ResponsesMessage {
		return &schemas.ResponsesMessage{ID: schemas.Ptr("msg_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant), Status: &status, Content: &schemas.ResponsesMessageContent{ContentBlocks: blocks}}
	}
	for name, blocks := range map[string][]schemas.ResponsesMessageContentBlock{
		"image first": {image, text}, "text first": {text, image}, "text between": {image, text, image},
	} {
		textAt := 0
		if blocks[0].Text == nil {
			textAt = 1
		}
		zero := 0
		var chunks []*ResponsesStreamChunk
		for i, resp := range []*schemas.BifrostResponsesStreamResponse{
			{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: &zero, Item: item("in_progress")},
			{Type: schemas.ResponsesStreamResponseTypeContentPartAdded, OutputIndex: &zero, ContentIndex: &textAt, ItemID: schemas.Ptr("msg_1"), Part: &schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("")}},
			{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: &zero, ContentIndex: &textAt, ItemID: schemas.Ptr("msg_1"), Delta: schemas.Ptr("hi")},
			{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: &zero, Item: item("completed", blocks...)},
		} {
			// The accumulator stores its own copy of every chunk.
			chunks = append(chunks, &ResponsesStreamChunk{ChunkIndex: i, StreamResponse: deepCopyResponsesStreamResponse(resp)})
		}
		messages := BuildResponsesMessagesFromChunks(chunks)
		require.Len(t, messages, 1, name)
		got := messages[0].Content.ContentBlocks
		require.Len(t, got, len(blocks), name)
		for i := range blocks {
			if blocks[i].Text != nil {
				require.NotNil(t, got[i].Text, name)
				require.Equal(t, "hi", *got[i].Text, name)
				continue
			}
			require.NotNil(t, got[i].ResponsesInputMessageContentBlockImage, name)
			*got[i].ImageURL = "changed"
		}
		for _, b := range chunks[3].StreamResponse.Item.Content.ContentBlocks {
			if b.ResponsesInputMessageContentBlockImage != nil {
				require.Equal(t, "data:image/png;base64,QQ==", *b.ImageURL, name)
			}
		}
	}
	require.Equal(t, "data:image/png;base64,QQ==", *image.ImageURL)
}

// TestBuildResponsesMessageSummaryItems pins that summary items that streamed apart stay apart, and that deltas of
// one item are joined, with or without a summary index.
func TestBuildResponsesMessageSummaryItems(t *testing.T) {
	build := func(deltas ...*schemas.BifrostResponsesStreamResponse) []schemas.ResponsesReasoningSummary {
		zero := 0
		item := &schemas.ResponsesMessage{ID: schemas.Ptr("rs_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}}
		chunks := []*ResponsesStreamChunk{{ChunkIndex: 0, StreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: &zero, Item: item}}}
		for i, d := range deltas {
			d.Type, d.OutputIndex, d.ItemID = schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta, &zero, schemas.Ptr("rs_1")
			chunks = append(chunks, &ResponsesStreamChunk{ChunkIndex: i + 1, StreamResponse: d})
		}
		messages := BuildResponsesMessagesFromChunks(chunks)
		require.Len(t, messages, 1)
		return messages[0].Summary
	}
	at := func(i int, text string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{SummaryIndex: &i, Delta: &text}
	}
	got := build(at(0, "on"), at(0, "e"), at(1, "two"))
	require.Len(t, got, 2)
	require.Equal(t, "one", got[0].Text)
	require.Equal(t, "two", got[1].Text)
	require.Equal(t, schemas.ResponsesReasoningContentBlockTypeSummaryText, got[1].Type)

	got = build(&schemas.BifrostResponsesStreamResponse{Delta: schemas.Ptr("a")}, &schemas.BifrostResponsesStreamResponse{Delta: schemas.Ptr("b")})
	require.Len(t, got, 1)
	require.Equal(t, "ab", got[0].Text)
}

// A Claude thinking block with display "omitted" streams no text, only its signature, and
// no content part opens it. The accumulated item still holds a reasoning_text block with an
// empty text beside the signature: replay skips a block without one, and Claude rejects a
// tool-use follow-up whose thinking block went missing.
// TestBuildResponsesMessageTakesTheDoneReasoningItem pins that the accumulated reasoning item
// is the one the client received. The deltas say where the text and signature streamed, not
// the item's shape: a Claude item carries its signature only in its labelled
// encrypted_content, which output_item.done holds, so a log built from the deltas alone would
// show a content signature the client never got.
func TestBuildResponsesMessageTakesTheDoneReasoningItem(t *testing.T) {
	acc := testResponsesAccumulator(t)
	label := schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, "sig-a")
	added := &schemas.ResponsesMessage{
		ID: schemas.Ptr("rs_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}},
	}
	done := &schemas.ResponsesMessage{
		ID: schemas.Ptr("rs_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning), Status: schemas.Ptr("completed"),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: schemas.Ptr("plan")}}},
		ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary:          []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "plan"}},
			EncryptedContent: schemas.Ptr(label),
		},
	}
	events := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), Item: added},
		{Type: schemas.ResponsesStreamResponseTypeReasoningSummaryPartAdded, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), ItemID: schemas.Ptr("rs_1"), SummaryIndex: schemas.Ptr(0),
			Part: &schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeSummaryText, Text: schemas.Ptr("")}},
		{Type: schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), ItemID: schemas.Ptr("rs_1"), SummaryIndex: schemas.Ptr(0), Delta: schemas.Ptr("plan")},
		{Type: schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), ItemID: schemas.Ptr("rs_1"), SummaryIndex: schemas.Ptr(0), Signature: schemas.Ptr("sig-a")},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), Item: done},
	}
	var chunks []*ResponsesStreamChunk
	for i, event := range events {
		chunks = append(chunks, &ResponsesStreamChunk{ChunkIndex: i, StreamResponse: event})
	}
	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	require.Len(t, msgs, 1)
	got, err := json.Marshal(msgs[0])
	require.NoError(t, err)
	want, err := json.Marshal(done)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got), "the accumulated item must be the item the client received")
}

func TestBuildResponsesMessageKeepsTextlessSignedThinking(t *testing.T) {
	acc := testResponsesAccumulator(t)
	item := &schemas.ResponsesMessage{
		ID: schemas.Ptr("rs_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}},
	}
	events := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), Item: item},
		{Type: schemas.ResponsesStreamResponseTypeReasoningSummaryPartAdded, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), ItemID: schemas.Ptr("rs_1"), SummaryIndex: schemas.Ptr(0),
			Part: &schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeSummaryText, Text: schemas.Ptr("")}},
		{Type: schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), ItemID: schemas.Ptr("rs_1"), SummaryIndex: schemas.Ptr(0), Signature: schemas.Ptr("sig-a")},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), Item: item},
	}
	var chunks []*ResponsesStreamChunk
	for i, event := range events {
		chunks = append(chunks, &ResponsesStreamChunk{ChunkIndex: i, StreamResponse: event})
	}
	msgs := acc.buildCompleteMessageFromResponsesStreamChunks(chunks)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].Content)
	require.Len(t, msgs[0].Content.ContentBlocks, 1)
	block := msgs[0].Content.ContentBlocks[0]
	require.Equal(t, schemas.ResponsesOutputMessageContentTypeReasoning, block.Type)
	require.NotNil(t, block.Text, "a signed block keeps an empty text")
	require.Equal(t, "", *block.Text)
	require.NotNil(t, block.Signature)
	require.Equal(t, "sig-a", *block.Signature)
}
