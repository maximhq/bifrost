package logging

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/logstore"
)

func TestSafeguardNativeVerdictCategories(t *testing.T) {
	raw := []byte(`[{"type":"dangerous_tool_use","status":{"type":"available","tool_uses":{"a":{"outcome":"flagged"},"b":{"type":"not_flagged"},"c":{"outcome":"free-form output"},"d":{"type":"unexpected type"}}}}]`)
	out, ok := nativeSafeguardOutcomes(&schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{SafeguardResults: raw}})
	if !ok || !reflect.DeepEqual(out, map[string]string{"a": "flagged", "b": "not_flagged", "c": "unavailable", "d": "unavailable"}) {
		t.Fatalf("unexpected logged verdicts: %v", out)
	}
	// An empty event-level list must not hide the completed response's verdicts.
	completed := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{SafeguardResults: json.RawMessage(`[]`), Response: &schemas.BifrostResponsesResponse{SafeguardResults: raw}}}
	if out, _ := nativeSafeguardOutcomes(completed); len(out) != 4 {
		t.Fatalf("verdicts hidden by an empty event-level list: %v", out)
	}
}

// TestSafeguardHeldRowSurvivesCleanup verifies a generation row waiting on gateway
// review is written when logging shuts down, and exactly once.
func TestSafeguardHeldRowSurvivesCleanup(t *testing.T) {
	held := func(plugin *LoggerPlugin) (*logstore.Log, *func(schemas.SafeguardReport)) {
		var verdict func(schemas.SafeguardReport)
		entry := &logstore.Log{ID: "generation", SafeguardsParsed: &logstore.LogSafeguards{Requested: true, Await: func(fn func(schemas.SafeguardReport)) { verdict = fn }}}
		plugin.enqueueLogEntry(entry, nil)
		if len(plugin.writeQueue) != 0 {
			t.Fatal("row must wait for its verdicts")
		}
		return entry, &verdict
	}
	t.Run("release while classifying", func(t *testing.T) {
		plugin := &LoggerPlugin{logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
		_, verdict := held(plugin)
		plugin.closed.Store(true)
		plugin.releaseHeldGuardrailRows()
		if len(plugin.writeQueue) != 1 {
			t.Fatalf("expected shutdown to write the held row, got %d writes", len(plugin.writeQueue))
		}
		(*verdict)(schemas.SafeguardReport{Outcomes: map[string]string{"call": "flagged"}})
		if len(plugin.writeQueue) != 1 {
			t.Fatalf("a verdict after release must not write the row again, got %d writes", len(plugin.writeQueue))
		}
	})
	t.Run("verdict lands while closing", func(t *testing.T) {
		plugin := &LoggerPlugin{logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
		_, verdict := held(plugin)
		plugin.closed.Store(true)
		(*verdict)(schemas.SafeguardReport{Outcomes: map[string]string{"call": "flagged"}, Scores: map[string]schemas.SafeguardScores{"call": {Classifier: schemas.Ptr(30), Reviewer: schemas.Ptr(70)}}})
		if len(plugin.writeQueue) != 1 {
			t.Fatalf("expected the row to be written after closing, got %d writes", len(plugin.writeQueue))
		}
		row := (<-plugin.writeQueue).log
		if row.SafeguardsParsed == nil || row.SafeguardsParsed.Outcome != "flagged" || row.SafeguardsParsed.ToolUses["call"] != "flagged" ||
			row.SafeguardsParsed.Scores["call"].Reviewer == nil || *row.SafeguardsParsed.Scores["call"].Reviewer != 70 {
			t.Fatalf("expected the verdict in the safeguards column, got %+v", row.SafeguardsParsed)
		}
	})
}

// TestSafeguardPresenceIsLogged checks the row records whether the attempt sent safeguards to
// the provider (the request builder's context flag, not the client's request) and whether the
// provider's response carried safeguard_results, on a unary response and on any stream event.
func TestSafeguardPresenceIsLogged(t *testing.T) {
	const model = "global.anthropic.claude-sonnet-5-5"
	results := json.RawMessage(`[{"type":"dangerous_tool_use","status":{"type":"available","tool_uses":{"toolu_1":{"type":"not_flagged"}}}}]`)
	responsesReq := func(requestType schemas.RequestType) *schemas.BifrostRequest {
		params := &schemas.ResponsesParameters{ExtraParams: map[string]interface{}{"safeguards": json.RawMessage(`[{"type":"dangerous_tool_use"}]`)}}
		return &schemas.BifrostRequest{RequestType: requestType, ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: model, Params: params}}
	}
	extra := func(requestType schemas.RequestType) schemas.BifrostResponseExtraFields {
		return schemas.BifrostResponseExtraFields{RequestType: requestType, Provider: schemas.Bedrock, OriginalModelRequested: model, ResolvedModelUsed: model}
	}
	unary := func(results json.RawMessage) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{Model: model, SafeguardResults: results, ExtraFields: extra(schemas.ResponsesRequest)}}
	}
	streamEvent := func(eventType schemas.ResponsesStreamResponseType, results json.RawMessage) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Type: eventType, SafeguardResults: results, ExtraFields: extra(schemas.ResponsesStreamRequest)}}
	}
	completed := func(results json.RawMessage) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeCompleted,
			Response:    &schemas.BifrostResponsesResponse{Model: model, SafeguardResults: results},
			ExtraFields: extra(schemas.ResponsesStreamRequest),
		}}
	}

	cases := []struct {
		name         string
		req          *schemas.BifrostRequest
		sentUpstream bool                       // the provider's request builder put safeguards on the wire
		chunks       []*schemas.BifrostResponse // non-final stream chunks
		final        *schemas.BifrostResponse
		rcvd         bool
		wantNoColumn bool
	}{
		{name: "unary safeguards sent upstream and results returned", req: responsesReq(schemas.ResponsesRequest), sentUpstream: true, final: unary(results), rcvd: true},
		{name: "unary safeguards sent upstream and no results returned", req: responsesReq(schemas.ResponsesRequest), sentUpstream: true, final: unary(nil)},
		{name: "client safeguards that never went upstream leave the column empty", req: responsesReq(schemas.ResponsesRequest), final: unary(nil), wantNoColumn: true},
		{
			name:         "stream results on a mid-stream safeguards_update are kept when the final chunk has none",
			req:          responsesReq(schemas.ResponsesStreamRequest),
			sentUpstream: true,
			chunks:       []*schemas.BifrostResponse{streamEvent(schemas.ResponsesStreamResponseTypeOutputTextDelta, nil), streamEvent(schemas.ResponsesStreamResponseTypeSafeguardsUpdate, results)},
			final:        completed(nil),
			rcvd:         true,
		},
		{name: "stream results on the completed event", req: responsesReq(schemas.ResponsesStreamRequest), sentUpstream: true, final: completed(results), rcvd: true},
		{name: "stream without results", req: responsesReq(schemas.ResponsesStreamRequest), sentUpstream: true, chunks: []*schemas.BifrostResponse{streamEvent(schemas.ResponsesStreamResponseTypeOutputTextDelta, nil)}, final: completed(nil)},
		// With the dangerous-tool-use beta header but no safeguards upstream, Anthropic answers a tool call with [].
		{name: "unary empty results list without safeguards upstream leaves the column empty", req: responsesReq(schemas.ResponsesRequest), final: unary(json.RawMessage(`[]`)), wantNoColumn: true},
		{
			name:         "stream empty results list without safeguards upstream leaves the column empty",
			req:          responsesReq(schemas.ResponsesStreamRequest),
			chunks:       []*schemas.BifrostResponse{streamEvent(schemas.ResponsesStreamResponseTypeSafeguardsUpdate, json.RawMessage(`[]`))},
			final:        completed(json.RawMessage(`[]`)),
			wantNoColumn: true,
		},
		{name: "unary empty results list with safeguards upstream is not counted as received", req: responsesReq(schemas.ResponsesRequest), sentUpstream: true, final: unary(json.RawMessage(`[ ]`))},
		{
			name:         "stream completed event with an empty event-level list still counts the nested results",
			req:          responsesReq(schemas.ResponsesStreamRequest),
			sentUpstream: true,
			final: &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:             schemas.ResponsesStreamResponseTypeCompleted,
				SafeguardResults: json.RawMessage(`[]`),
				Response:         &schemas.BifrostResponsesResponse{Model: model, SafeguardResults: results},
				ExtraFields:      extra(schemas.ResponsesStreamRequest),
			}},
			rcvd: true,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
			if err != nil {
				t.Fatalf("Init() error = %v", err)
			}
			requestID := fmt.Sprintf("req-safeguard-presence-%d", i)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
			if _, _, err := plugin.PreLLMHook(ctx, tc.req); err != nil {
				t.Fatalf("PreLLMHook() error = %v", err)
			}
			if tc.sentUpstream {
				ctx.SetValue(schemas.BifrostContextKeySafeguardsSent, true)
			}
			for _, chunk := range tc.chunks {
				if _, _, err := plugin.PostLLMHook(ctx, chunk, nil); err != nil {
					t.Fatalf("PostLLMHook() chunk error = %v", err)
				}
			}
			if tc.final.ResponsesStreamResponse != nil {
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			}
			if _, _, err := plugin.PostLLMHook(ctx, tc.final, nil); err != nil {
				t.Fatalf("PostLLMHook() final error = %v", err)
			}
			if err := plugin.Cleanup(); err != nil {
				t.Fatalf("Cleanup() error = %v", err)
			}
			row, err := store.FindByID(context.Background(), requestID)
			if err != nil {
				t.Fatalf("FindByID() error = %v", err)
			}
			if tc.wantNoColumn {
				if row.SafeguardsParsed != nil {
					t.Fatalf("expected no safeguards column, got %+v", row.SafeguardsParsed)
				}
				return
			}
			if row.SafeguardsParsed == nil {
				t.Fatal("expected the safeguards column")
			}
			if row.SafeguardsParsed.Sent != tc.sentUpstream || row.SafeguardsParsed.ResultsReceived != tc.rcvd {
				t.Fatalf("safeguards_sent=%v safeguard_results_received=%v, want %v %v", row.SafeguardsParsed.Sent, row.SafeguardsParsed.ResultsReceived, tc.sentUpstream, tc.rcvd)
			}
		})
	}
}

// TestSafeguardPresenceOnErrorRowWithoutPending checks the error row written with no pending
// entry still records that the attempt sent safeguards upstream.
func TestSafeguardPresenceOnErrorRowWithoutPending(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-safeguard-presence-no-pending")
	ctx.SetValue(schemas.BifrostContextKeySafeguardsSent, true)
	statusCode := 400
	bifrostErr := &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     &statusCode,
		Error:          &schemas.ErrorField{Message: "provider rejected the request"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RequestType:            schemas.ResponsesRequest,
			Provider:               schemas.Vertex,
			OriginalModelRequested: "claude-opus-4-8",
			ResolvedModelUsed:      "claude-opus-4-8",
		},
	}
	if _, _, err := plugin.PostLLMHook(ctx, nil, bifrostErr); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	row, err := store.FindByID(context.Background(), "req-safeguard-presence-no-pending")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.SafeguardsParsed == nil || !row.SafeguardsParsed.Sent || row.SafeguardsParsed.ResultsReceived {
		t.Fatalf("expected safeguards_sent only on the error row, got %+v", row.SafeguardsParsed)
	}
}

// BenchmarkSafeguardPresence measures the checks the presence flags add: one context read when
// a row is written and one check per stream chunk, here on traffic that carries neither field.
func BenchmarkSafeguardPresence(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "bench")
	chunk := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta}}
	withResults := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
		Type:             schemas.ResponsesStreamResponseTypeSafeguardsUpdate,
		SafeguardResults: json.RawMessage(`[{"type":"dangerous_tool_use","status":{"type":"available","tool_uses":{"toolu_1":{"type":"not_flagged"}}}}]`),
	}}
	b.Run("row", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			addSafeguardPresence(nil, ctx, false)
		}
	})
	b.Run("stream chunk", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = len(safeguardResultsOf(chunk)) > 0
		}
	})
	b.Run("stream chunk with results", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = len(safeguardResultsOf(withResults)) > 0
		}
	})
}
