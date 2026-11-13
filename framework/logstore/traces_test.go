package logstore

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTraceTestStore(t testing.TB) *RDBLogStore {
	t.Helper()
	store, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "traces.db")}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return store
}

// newPostgresTraceTestStore returns a store on fresh trace tables in the package's Postgres test
// schema, and skips when Postgres is not reachable.
func newPostgresTraceTestStore(t *testing.T) *RDBLogStore {
	t.Helper()
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping")
	}
	for _, model := range traceModels() {
		require.NoError(t, db.Migrator().DropTable(model))
	}
	require.NoError(t, db.AutoMigrate(traceModels()...))
	return &RDBLogStore{db: db, logger: testLogger{}}
}

// TestTraceSpanPartsAreStoredOncePerContent pins the retry rule: an SDK that resends a batch stores
// no second copy of a part, while a different payload for the same span is kept as its own part.
func TestTraceSpanPartsAreStoredOncePerContent(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)

	base := &TraceSpanPart{ProjectID: "p1", TraceID: "t1", SpanID: "s1", RowID: "row-1", Source: TraceSourceBraintrust, ReceivedAt: now, Payload: `{"input":"hi"}`}
	merge := &TraceSpanPart{ProjectID: "p1", TraceID: "t1", SpanID: "s1", RowID: "row-1", Source: TraceSourceBraintrust, ReceivedAt: now.Add(time.Second), IsMerge: true, Payload: `{"output":"hello"}`}
	inserted, err := store.BatchCreateTraceSpanParts(ctx, []*TraceSpanPart{base, merge})
	require.NoError(t, err)
	assert.Equal(t, 2, inserted)

	retry := &TraceSpanPart{ProjectID: "p1", TraceID: "t1", SpanID: "s1", RowID: "row-1", Source: TraceSourceBraintrust, ReceivedAt: now.Add(time.Minute), Payload: `{"input":"hi"}`}
	inserted, err = store.BatchCreateTraceSpanParts(ctx, []*TraceSpanPart{retry})
	require.NoError(t, err)
	assert.Zero(t, inserted, "a resent part with the same content is not stored twice")

	parts, err := store.ListTraceSpanParts(ctx, "p1", "t1", "s1")
	require.NoError(t, err)
	require.Len(t, parts, 2)
	assert.False(t, parts[0].IsMerge, "parts come back in receive order")
	assert.True(t, parts[1].IsMerge)
	assert.Equal(t, now, parts[0].ReceivedAt.UTC(), "the first receive time is kept, not the retry's")

	other, err := store.ListTraceSpanParts(ctx, "p2", "t1", "s1")
	require.NoError(t, err)
	assert.Empty(t, other, "parts are scoped to their project")
}

// TestTraceSpanIdentityIsProjectTraceSpan pins the span key. OTLP span ids are unique only inside
// one trace, so the same span id in two traces, or in two projects, must stay two rows.
func TestTraceSpanIdentityIsProjectTraceSpan(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)

	spans := []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "s1", Name: "root", Kind: TraceSpanKindTask, Source: TraceSourceOTel, StartTime: start},
		{ProjectID: "p1", TraceID: "t2", SpanID: "s1", Name: "other trace", Kind: TraceSpanKindTask, Source: TraceSourceOTel, StartTime: start},
		{ProjectID: "p2", TraceID: "t1", SpanID: "s1", Name: "other project", Kind: TraceSpanKindTask, Source: TraceSourceOTel, StartTime: start},
	}
	require.NoError(t, store.UpsertTraceSpans(ctx, spans))

	for _, want := range spans {
		got, err := store.ListTraceSpans(ctx, want.ProjectID, want.TraceID)
		require.NoError(t, err)
		require.Len(t, got, 1, "%s/%s holds its own span", want.ProjectID, want.TraceID)
		assert.Equal(t, want.Name, got[0].Name, "%s/%s keeps its own row", want.ProjectID, want.TraceID)
	}
}

// TestUpsertTraceSpanReplacesTheFoldedRow pins the refold write: a later fold of the same span
// replaces the stored row, and parsed fields round-trip through their stored columns.
func TestUpsertTraceSpanReplacesTheFoldedRow(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(250 * time.Millisecond)

	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "root", Name: "agent", Kind: TraceSpanKindTask, Source: TraceSourceBraintrust, StartTime: start},
		{ProjectID: "p1", TraceID: "t1", SpanID: "llm", ParentSpanIDsParsed: []string{"root"}, Name: "chat", Kind: TraceSpanKindLLM, Source: TraceSourceBraintrust, StartTime: start.Add(10 * time.Millisecond), Partial: true},
	}))
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "llm", ParentSpanIDsParsed: []string{"root", "extra"}, Name: "chat", Kind: TraceSpanKindLLM, Source: TraceSourceBraintrust,
			StartTime: start.Add(10 * time.Millisecond), EndTime: &end, Model: "gpt-4o", Provider: "openai", PromptTokens: 320, CompletionTokens: 72, TotalTokens: 392, CachedReadTokens: 64,
			TagsParsed: []string{"demo", "full-trace"}, MetadataParsed: map[string]any{"finish_reason": "tool_calls"}, Input: `[{"role":"user","content":"hi"}]`, Output: `{"content":"hello"}`},
	}))

	got, err := store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, got, 2, "the refold replaced the span, it did not add a row")
	assert.Equal(t, "root", got[0].SpanID, "spans come back in start order")
	llm := got[1]
	assert.False(t, llm.Partial)
	require.NotNil(t, llm.EndTime)
	assert.Equal(t, end, llm.EndTime.UTC())
	assert.Equal(t, 392, llm.TotalTokens)
	assert.Equal(t, 64, llm.CachedReadTokens)
	assert.Equal(t, []string{"root", "extra"}, llm.ParentSpanIDsParsed, "every parent a Braintrust span names is kept")
	assert.Equal(t, "root", llm.ParentSpanID, "the tree parent is the first one")
	assert.Equal(t, []string{"demo", "full-trace"}, llm.TagsParsed)
	assert.Equal(t, "tool_calls", llm.MetadataParsed["finish_reason"])
	assert.Equal(t, 240.0, *llm.DurationMs, "duration is derived from start and end")
}

// TestRecomputeTraceRollupCountsEachCallOnce pins the no-double-count rule. A span linked to a
// gateway row is counted with the gateway's snapshot, never with the numbers the SDK reported for
// the same call, and an unlinked span is counted with its own.
func TestRecomputeTraceRollupCountsEachCallOnce(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(800 * time.Millisecond)
	llmEnd := start.Add(300 * time.Millisecond)

	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "root", Name: "agent", Kind: TraceSpanKindTask, Source: TraceSourceBraintrust, StartTime: start, EndTime: &end,
			Input: `"question"`, Output: `"answer"`, TagsParsed: []string{"demo"}, SessionID: "sess-1", UserID: "user-1"},
		// Went through the gateway: the SDK says 100 tokens, the gateway says 120 and priced it.
		{ProjectID: "p1", TraceID: "t1", SpanID: "linked", ParentSpanIDsParsed: []string{"root"}, Name: "chat", Kind: TraceSpanKindLLM, Source: TraceSourceBraintrust,
			StartTime: start.Add(10 * time.Millisecond), EndTime: &llmEnd, PromptTokens: 80, CompletionTokens: 20, TotalTokens: 100,
			LinkMethod: "header", LinkSnapshotParsed: &TraceLinkSnapshot{PromptTokens: 90, CompletionTokens: 30, TotalTokens: 120, CachedReadTokens: 10, Cost: new(0.004)}},
		// Called the provider directly, SDK sent no cost, Bifrost estimated one.
		{ProjectID: "p1", TraceID: "t1", SpanID: "direct", ParentSpanIDsParsed: []string{"root"}, Name: "chat", Kind: TraceSpanKindLLM, Source: TraceSourceBraintrust,
			StartTime: start.Add(400 * time.Millisecond), EndTime: &end, PromptTokens: 40, CompletionTokens: 10, TotalTokens: 50, Cost: new(0.001), CostEstimated: true},
		// Has tokens but no price could be found.
		{ProjectID: "p1", TraceID: "t1", SpanID: "unpriced", ParentSpanIDsParsed: []string{"root"}, Name: "chat", Kind: TraceSpanKindLLM, Source: TraceSourceBraintrust,
			StartTime: start.Add(500 * time.Millisecond), EndTime: &end, PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10, Status: TraceSpanStatusError},
	}))

	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, "root", trace.RootSpanID)
	assert.Equal(t, "agent", trace.Name)
	assert.False(t, trace.InProgress)
	assert.Equal(t, `"question"`, trace.Input)
	assert.Equal(t, `"answer"`, trace.Output)
	assert.Equal(t, "sess-1", trace.SessionID)
	assert.Equal(t, []string{"demo"}, trace.TagsParsed)
	assert.Equal(t, 800.0, *trace.DurationMs)
	assert.Equal(t, 4, trace.SpanCount)
	assert.Equal(t, 3, trace.LLMSpanCount)
	assert.Equal(t, 1, trace.LinkedSpanCount)
	assert.Equal(t, 1, trace.ErrorCount)
	assert.Equal(t, 180, trace.TotalTokens, "120 from the gateway, 50 and 10 from the unlinked spans; the linked span's own 100 is not added")
	assert.Equal(t, 135, trace.PromptTokens)
	assert.Equal(t, 45, trace.CompletionTokens)
	assert.Equal(t, 10, trace.CachedReadTokens)
	assert.InDelta(t, 0.005, *trace.Cost, 1e-9)
	assert.InDelta(t, 0.001, *trace.EstimatedCost, 1e-9, "only the Bifrost-priced share is marked estimated")
	assert.Equal(t, 1, trace.UnpricedSpanCount)

	stored, err := store.FindTrace(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 180, stored.TotalTokens, "the rollup is persisted")
	_, err = store.FindTrace(ctx, "p1", "missing")
	require.ErrorIs(t, err, ErrNotFound)
}

// TestRecomputeTraceRollupRereadsNextRootWhenFirstGainsParent pins the root rule under a concurrent
// merge. The first parentless span gains a parent between the summary read and the root reread, so
// the rollup takes the next parentless span and loads its payload instead of its empty summary.
func TestRecomputeTraceRollupRereadsNextRootWhenFirstGainsParent(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(time.Second)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "a", Name: "a", Kind: TraceSpanKindTask, Source: TraceSourceBraintrust, StartTime: start, EndTime: &end, Input: `"a-in"`, Output: `"a-out"`},
		{ProjectID: "p1", TraceID: "t1", SpanID: "b", Name: "b", Kind: TraceSpanKindTask, Source: TraceSourceBraintrust, StartTime: start.Add(time.Millisecond), EndTime: &end, Input: `"b-in"`, Output: `"b-out"`},
	}))

	// A merge lands after the summaries are read: span a now names b as its parent.
	reads := 0
	name := "test:reparent-before-root-reread"
	require.NoError(t, store.db.Callback().Query().Before("gorm:query").Register(name, func(db *gorm.DB) {
		if db.Statement.Table != "trace_spans" {
			return
		}
		reads++
		if reads == 2 {
			require.NoError(t, db.Session(&gorm.Session{NewDB: true}).Exec(
				"UPDATE trace_spans SET parent_span_id = 'b', parent_span_ids = '[\"b\"]' WHERE span_id = 'a'").Error)
		}
	}))
	t.Cleanup(func() { _ = store.db.Callback().Query().Remove(name) })

	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, "b", trace.RootSpanID)
	assert.Equal(t, `"b-in"`, trace.Input)
	assert.Equal(t, `"b-out"`, trace.Output)
}

// TestRecomputeTraceRollupCountsOneResponseIDOnce pins that a wrapper span and its child reporting
// the same provider response id are one call: its tokens and cost count once, from the linked
// span's snapshot when one of them is linked, and once with no gateway at all.
func TestRecomputeTraceRollupCountsOneResponseIDOnce(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(time.Second)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "linked", SpanID: "a", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "resp-1",
			TotalTokens: 100, LinkMethod: "header", LinkSnapshotParsed: &TraceLinkSnapshot{TotalTokens: 100, PromptTokens: 60, CompletionTokens: 40, Cost: new(0.01)}},
		{ProjectID: "p1", TraceID: "linked", SpanID: "b", ParentSpanIDsParsed: []string{"a"}, Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end,
			ProviderResponseID: "resp-1", TotalTokens: 100, PromptTokens: 60, CompletionTokens: 40, Cost: new(0.02)},
		{ProjectID: "p1", TraceID: "bare", SpanID: "a", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "resp-2", TotalTokens: 70, Cost: new(0.03)},
		{ProjectID: "p1", TraceID: "bare", SpanID: "b", ParentSpanIDsParsed: []string{"a"}, Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "resp-2", TotalTokens: 70, Cost: new(0.03)},
		{ProjectID: "p1", TraceID: "bare", SpanID: "c", ParentSpanIDsParsed: []string{"a"}, Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "resp-3", TotalTokens: 5},
	}))

	trace, err := store.RecomputeTraceRollup(ctx, "p1", "linked")
	require.NoError(t, err)
	assert.Equal(t, 100, trace.TotalTokens, "the call is counted once, from the gateway snapshot")
	assert.Equal(t, 60, trace.PromptTokens)
	require.NotNil(t, trace.Cost)
	assert.InDelta(t, 0.01, *trace.Cost, 1e-9)

	trace, err = store.RecomputeTraceRollup(ctx, "p1", "bare")
	require.NoError(t, err)
	assert.Equal(t, 75, trace.TotalTokens, "resp-2 counts once; a different response id is a separate call")
	require.NotNil(t, trace.Cost)
	assert.InDelta(t, 0.03, *trace.Cost, 1e-9)
	assert.Equal(t, 1, trace.UnpricedSpanCount)
}

// TestRecomputeTraceRollupCountsTheSpanWithUsage pins the pick among spans that share a response id
// and have no snapshot: the span that carries tokens and cost is the one counted, even when an
// empty wrapper span started before it.
func TestRecomputeTraceRollupCountsTheSpanWithUsage(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(time.Second)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "wrapper", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "resp-1"},
		{ProjectID: "p1", TraceID: "t1", SpanID: "child", ParentSpanIDsParsed: []string{"wrapper"}, Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start.Add(10 * time.Millisecond), EndTime: &end,
			ProviderResponseID: "resp-1", TotalTokens: 100, Cost: new(0.02)},
	}))
	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 100, trace.TotalTokens, "the child's usage is counted, not the empty wrapper's")
	require.NotNil(t, trace.Cost)
	assert.InDelta(t, 0.02, *trace.Cost, 1e-9)
	assert.Equal(t, 2, trace.LLMSpanCount)
}

// TestRecomputeTraceRollupTakesUsageAndCostFromDifferentSpans pins the split case: spans that share
// a response id and have no snapshot, one reporting only tokens and the other only cost, are one
// call whose tokens and cost both count once, in either order.
func TestRecomputeTraceRollupTakesUsageAndCostFromDifferentSpans(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(time.Second)
	for _, traceID := range []string{"tokens-first", "cost-first"} {
		tokens := &TraceSpan{ProjectID: "p1", TraceID: traceID, SpanID: "tokens", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end,
			ProviderResponseID: "resp-1", TotalTokens: 100, PromptTokens: 60, CompletionTokens: 40}
		cost := &TraceSpan{ProjectID: "p1", TraceID: traceID, SpanID: "cost", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end,
			ProviderResponseID: "resp-1", Cost: new(0.02)}
		if traceID == "cost-first" {
			cost.StartTime, tokens.StartTime = start, start.Add(time.Millisecond)
			require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{cost, tokens}))
		} else {
			tokens.StartTime, cost.StartTime = start, start.Add(time.Millisecond)
			require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{tokens, cost}))
		}
		trace, err := store.RecomputeTraceRollup(ctx, "p1", traceID)
		require.NoError(t, err)
		assert.Equal(t, 100, trace.TotalTokens, traceID)
		assert.Equal(t, 60, trace.PromptTokens, traceID)
		assert.Equal(t, 40, trace.CompletionTokens, traceID)
		require.NotNil(t, trace.Cost, traceID)
		assert.InDelta(t, 0.02, *trace.Cost, 1e-9, traceID)
		assert.Equal(t, 0, trace.UnpricedSpanCount, traceID)
	}
}

// TestSpanWriteIsStampedAfterTheVersionItWasBuiltFrom pins the row version a span write carries:
// now when this clock is ahead of the version the span was built from, a microsecond past that
// version when it is behind, and the version itself for an enrichment copy.
func TestSpanWriteIsStampedAfterTheVersionItWasBuiltFrom(t *testing.T) {
	fresh := &TraceSpan{}
	require.NoError(t, fresh.BeforeCreate(nil))
	assert.WithinDuration(t, time.Now().UTC(), fresh.UpdatedAt, time.Minute, "a new span is stamped now")

	past := time.Now().UTC().Add(-time.Hour)
	behind := &TraceSpan{UpdatedAt: past}
	require.NoError(t, behind.BeforeCreate(nil))
	assert.WithinDuration(t, time.Now().UTC(), behind.UpdatedAt, time.Minute, "a span read an hour ago is stamped now")

	future := time.Now().UTC().Add(time.Hour)
	ahead := &TraceSpan{UpdatedAt: future}
	require.NoError(t, ahead.BeforeCreate(nil))
	assert.Equal(t, future.Add(time.Microsecond), ahead.UpdatedAt, "a version from a clock ahead of this one is passed by a microsecond")

	copied := &TraceSpan{UpdatedAt: future, keepUpdatedAt: true}
	require.NoError(t, copied.BeforeCreate(nil))
	assert.Equal(t, future, copied.UpdatedAt, "an enrichment copy keeps the version it read")
}

// TestRollupKeepsTheTokenBreakdownOfADuplicateSpan pins that when the span counted for a response
// id reports only a total, the prompt and completion split comes from a span of the same call that
// breaks the same total down, in either order.
func TestRollupKeepsTheTokenBreakdownOfADuplicateSpan(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(time.Second)
	for _, traceID := range []string{"wrapper-first", "child-first"} {
		wrapper := &TraceSpan{ProjectID: "p1", TraceID: traceID, SpanID: "wrapper", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end,
			ProviderResponseID: "r1", TotalTokens: 100, Cost: new(0.02)}
		child := &TraceSpan{ProjectID: "p1", TraceID: traceID, SpanID: "child", ParentSpanID: "wrapper", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start.Add(time.Millisecond), EndTime: &end,
			ProviderResponseID: "r1", TotalTokens: 100, PromptTokens: 60, CompletionTokens: 40}
		if traceID == "child-first" {
			child.StartTime, wrapper.StartTime = start, start.Add(time.Millisecond)
			require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{child, wrapper}))
		} else {
			require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{wrapper, child}))
		}
		trace, err := store.RecomputeTraceRollup(ctx, "p1", traceID)
		require.NoError(t, err)
		assert.Equal(t, 100, trace.TotalTokens, traceID)
		assert.Equal(t, 60, trace.PromptTokens, traceID)
		assert.Equal(t, 40, trace.CompletionTokens, traceID)
		require.NotNil(t, trace.Cost, traceID)
		assert.InDelta(t, 0.02, *trace.Cost, 1e-9, traceID)
	}
}

// TestRecomputeTraceRollupPrefersTheSDKCostOverAnEstimate pins that when the span chosen for a
// response id carries an estimated cost and a span of the same call reports the SDK's own cost, the
// rollup takes the SDK cost and does not count it as estimated.
func TestRecomputeTraceRollupPrefersTheSDKCostOverAnEstimate(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(time.Second)
	wrapper := &TraceSpan{ProjectID: "p1", TraceID: "t1", SpanID: "wrapper", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end,
		ProviderResponseID: "resp-1", TotalTokens: 100, PromptTokens: 60, CompletionTokens: 40, Cost: new(0.01), CostEstimated: true}
	child := &TraceSpan{ProjectID: "p1", TraceID: "t1", SpanID: "child", ParentSpanID: "wrapper", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start.Add(time.Millisecond), EndTime: &end,
		ProviderResponseID: "resp-1", TotalTokens: 100, PromptTokens: 60, CompletionTokens: 40, Cost: new(0.02)}
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{wrapper, child}))
	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 100, trace.TotalTokens)
	require.NotNil(t, trace.Cost)
	assert.InDelta(t, 0.02, *trace.Cost, 1e-9, "the SDK's cost wins over the estimate")
	assert.Nil(t, trace.EstimatedCost, "nothing in the total is estimated")
}

// TestRecomputeTraceRollupSkipsAResponseIDASnapshotCovers pins the fallback-chain case: a linked
// span's snapshot covers the provider response ids of its chain, so an unlinked span that reports
// one of them is the same call and adds nothing.
func TestRecomputeTraceRollupSkipsAResponseIDASnapshotCovers(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(time.Second)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "outer", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end,
			LinkMethod: "header", LinkSnapshotParsed: &TraceLinkSnapshot{TotalTokens: 120, Cost: new(0.004), ResponseIDs: []string{"r1"}}},
		{ProjectID: "p1", TraceID: "t1", SpanID: "inner", ParentSpanIDsParsed: []string{"outer"}, Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end,
			ProviderResponseID: "r1", TotalTokens: 120, Cost: new(0.009)},
		{ProjectID: "p1", TraceID: "t1", SpanID: "other", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "r2", TotalTokens: 5},
	}))
	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 125, trace.TotalTokens, "r1 counts once from the snapshot; r2 is another call")
	require.NotNil(t, trace.Cost)
	assert.InDelta(t, 0.004, *trace.Cost, 1e-9)
	assert.Equal(t, 3, trace.LLMSpanCount)
}

// TestRecomputeTraceRollupCountsDistinctGatewayCallsThatShareAnSDKResponseID pins that two linked
// spans are told apart by the gateway call each snapshot describes, not by the response id the SDK
// reported: a wrapper that returns its child's response after a gateway call of its own is two
// calls. Two spans linked to the same gateway call still count once, and a bare span that reports
// a response id a counted snapshot covers adds nothing.
func TestRecomputeTraceRollupCountsDistinctGatewayCallsThatShareAnSDKResponseID(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(time.Second)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "child", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "shared",
			LinkMethod: "header", LinkSnapshotParsed: &TraceLinkSnapshot{TotalTokens: 120, Cost: new(0.004), ResponseIDs: []string{"g1"}}},
		{ProjectID: "p1", TraceID: "t1", SpanID: "wrapper", ParentSpanIDsParsed: []string{"child"}, Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "shared",
			LinkMethod: "header", LinkSnapshotParsed: &TraceLinkSnapshot{TotalTokens: 8, Cost: new(0.001), ResponseIDs: []string{"g2"}}},
		{ProjectID: "p1", TraceID: "t1", SpanID: "twin", ParentSpanIDsParsed: []string{"child"}, Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "shared",
			LinkMethod: "header", LinkSnapshotParsed: &TraceLinkSnapshot{TotalTokens: 120, Cost: new(0.004), ResponseIDs: []string{"g1"}}},
		{ProjectID: "p1", TraceID: "t1", SpanID: "bare", ParentSpanIDsParsed: []string{"child"}, Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end, ProviderResponseID: "g2", TotalTokens: 8, Cost: new(0.009)},
	}))
	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 128, trace.TotalTokens, "g1 and g2 are two gateway calls; the twin of g1 and the bare span add nothing")
	require.NotNil(t, trace.Cost)
	assert.InDelta(t, 0.005, *trace.Cost, 1e-9)
}

// TestRecomputeTraceRollupListsTraceBeforeItsRoot pins the rootless case. OTel exports only
// finished spans, so children land before the root: the trace is listed at once, marked in
// progress, and completes when the root arrives.
func TestRecomputeTraceRollupListsTraceBeforeItsRoot(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	childEnd := start.Add(100 * time.Millisecond)

	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "child", ParentSpanIDsParsed: []string{"root"}, Name: "retrieve", Kind: TraceSpanKindRetriever, Source: TraceSourceOTel, StartTime: start.Add(5 * time.Millisecond), EndTime: &childEnd},
	}))
	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.True(t, trace.InProgress, "no span without a missing parent has arrived yet")
	assert.Empty(t, trace.RootSpanID)
	assert.Equal(t, "retrieve", trace.Name, "the earliest span names the trace until the root lands")
	assert.Equal(t, 1, trace.SpanCount)
	created := trace.CreatedAt

	rootEnd := start.Add(time.Second)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "root", Name: "agent", Kind: TraceSpanKindAgent, Source: TraceSourceOTel, StartTime: start, EndTime: &rootEnd},
	}))
	trace, err = store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.False(t, trace.InProgress)
	assert.Equal(t, "root", trace.RootSpanID)
	assert.Equal(t, "agent", trace.Name)
	assert.Equal(t, 2, trace.SpanCount)
	assert.Equal(t, created.UTC(), trace.CreatedAt.UTC(), "the first time the trace was seen is kept")
}

// TestRecomputeTraceRollupCompletesALangfuseTraceFromItsObservations pins the Langfuse trace
// container: trace-create stores a root span with the trace's own id and no end time, so the trace
// ends when every observation under it has ended. An ordinary root with no end time stays open.
func TestRecomputeTraceRollupCompletesALangfuseTraceFromItsObservations(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	end := start.Add(1100 * time.Millisecond)
	container := &TraceSpan{ProjectID: "p1", TraceID: "tr-1", SpanID: "tr-1", Name: "chat-app", Kind: TraceSpanKindTask, Source: TraceSourceLangfuse, StartTime: start}

	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{container,
		{ProjectID: "p1", TraceID: "tr-1", SpanID: "gen-1", ParentSpanIDsParsed: []string{"tr-1"}, Kind: TraceSpanKindLLM, Source: TraceSourceLangfuse, StartTime: start.Add(100 * time.Millisecond)},
	}))
	trace, err := store.RecomputeTraceRollup(ctx, "p1", "tr-1")
	require.NoError(t, err)
	assert.True(t, trace.InProgress, "an observation is still running")
	assert.Nil(t, trace.EndTime)

	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "tr-1", SpanID: "gen-1", ParentSpanIDsParsed: []string{"tr-1"}, Kind: TraceSpanKindLLM, Source: TraceSourceLangfuse, StartTime: start.Add(100 * time.Millisecond), EndTime: &end},
	}))
	trace, err = store.RecomputeTraceRollup(ctx, "p1", "tr-1")
	require.NoError(t, err)
	assert.False(t, trace.InProgress, "every observation has ended")
	require.NotNil(t, trace.EndTime)
	assert.True(t, end.Equal(*trace.EndTime))
	require.NotNil(t, trace.DurationMs)
	assert.InDelta(t, 1100, *trace.DurationMs, 1)
	assert.Equal(t, "tr-1", trace.RootSpanID)

	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t2", SpanID: "root", Kind: TraceSpanKindAgent, Source: TraceSourceOTel, StartTime: start},
		{ProjectID: "p1", TraceID: "t2", SpanID: "child", ParentSpanIDsParsed: []string{"root"}, Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: start, EndTime: &end},
	}))
	trace, err = store.RecomputeTraceRollup(ctx, "p1", "t2")
	require.NoError(t, err)
	assert.True(t, trace.InProgress, "a root span that has not ended keeps its trace open")
	assert.Nil(t, trace.EndTime)
}

// TestMarkTracesDirtyAndListDirty pins the recompute queue: a fold, link or score marks its trace,
// and the delayed pass finds exactly the marked traces.
func TestMarkTracesDirtyAndListDirty(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC()
	for _, traceID := range []string{"t1", "t2"} {
		require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: traceID, SpanID: "root", Name: "agent", Kind: TraceSpanKindTask, Source: TraceSourceOTel, StartTime: start}}))
		_, err := store.RecomputeTraceRollup(ctx, "p1", traceID)
		require.NoError(t, err)
	}
	dirty, err := store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, dirty, "nothing is queued until a trace is marked")

	keys := []TraceKey{{ProjectID: "p1", TraceID: "t2"}, {ProjectID: "p1", TraceID: "never-seen"}}
	require.NoError(t, store.MarkTracesDirty(ctx, keys))
	dirty, err = store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Len(t, dirty, 2, "a trace marked before its first rollup is queued too")
	assert.ElementsMatch(t, keys, []TraceKey{dirty[0].TraceKey, dirty[1].TraceKey})

	// A trace marked again after it was listed stays queued: the clear names the mark it saw, and
	// a clear for an older mark queues the trace once more.
	stale := dirty[0]
	stale.MarkedAt = stale.MarkedAt.Add(-time.Minute)
	require.NoError(t, store.ClearTraceDirty(ctx, stale))
	remaining, err := store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Len(t, remaining, 2, "a clear for an older mark leaves the trace queued")

	var relisted DirtyTrace
	for _, mark := range remaining {
		if mark.TraceKey == dirty[0].TraceKey {
			relisted = mark
		}
	}
	require.Equal(t, dirty[0].TraceKey, relisted.TraceKey)
	require.NoError(t, store.ClearTraceDirty(ctx, relisted))
	remaining, err = store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	assert.Equal(t, dirty[1].TraceKey, remaining[0].TraceKey)
}

// TestTraceSpanLinksAreStoredOncePerGatewayRow pins the link rule: a span holds one link per
// gateway row, a repeat link is a no-op, and links are found again from the gateway side.
func TestTraceSpanLinksAreStoredOncePerGatewayRow(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	link := func(logID string) *TraceSpanLink {
		return &TraceSpanLink{ProjectID: "p1", TraceID: "t1", SpanID: "s1", LogKind: TraceLinkedLogKindLLM, LogID: logID, Method: "header"}
	}
	require.NoError(t, store.CreateTraceSpanLinks(ctx, []*TraceSpanLink{link("log-1"), link("log-2")}))
	require.NoError(t, store.CreateTraceSpanLinks(ctx, []*TraceSpanLink{link("log-1")}), "a repeat link is a no-op")

	links, err := store.ListTraceSpanLinks(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, links, 2, "the fallback chain keeps one link per gateway row")

	byLog, err := store.FindTraceSpanLinksByLog(ctx, TraceLinkedLogKindLLM, []string{"log-2", "log-9"})
	require.NoError(t, err)
	require.Len(t, byLog, 1)
	assert.Equal(t, "s1", byLog[0].SpanID)

	// Deleting one span's links leaves every other span's.
	require.NoError(t, store.CreateTraceSpanLinks(ctx, []*TraceSpanLink{{ProjectID: "p1", TraceID: "t1", SpanID: "s2", LogKind: TraceLinkedLogKindLLM, LogID: "log-3", Method: "fingerprint"}}))
	require.NoError(t, store.DeleteTraceSpanLinks(ctx, "p1", "t1", "s1"))
	links, err = store.ListTraceSpanLinks(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, "s2", links[0].SpanID)
}

// TestTraceScoresFeedTheRollup pins scores: a score written again under the same id replaces the
// first, and the trace rollup carries the mean of each numeric score name.
func TestTraceScoresFeedTheRollup(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	end := now.Add(time.Second)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: TraceSourceBraintrust, Name: "root", Kind: TraceSpanKindTask, StartTime: now, EndTime: &end}}))

	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
		{ID: "sc1", ProjectID: "p1", TraceID: "t1", SpanID: "root", Name: "accuracy", Value: new(0.5), Source: "sdk"},
		{ID: "sc2", ProjectID: "p1", TraceID: "t1", Name: "accuracy", Value: new(1.0), Source: "human", Author: "reviewer"},
		{ID: "sc3", ProjectID: "p1", TraceID: "t1", Name: "label", StringValue: "good", Source: "human"},
	}))
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "sc1", ProjectID: "p1", TraceID: "t1", SpanID: "root", Name: "accuracy", Value: new(0.0), Source: "sdk"}}))

	scores, err := store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, scores, 3, "the rewritten score replaced its first version")

	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"accuracy": 0.5}, trace.ScoresParsed, "numeric scores are averaged by name; text scores are left out")

	require.NoError(t, store.DeleteTraceScore(ctx, "p1", "sc2"))
	trace, err = store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"accuracy": 0}, trace.ScoresParsed)
	stored, err := store.FindTrace(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"accuracy": 0}, stored.ScoresParsed, "a score that drops to zero is still stored")
}

// An expired score is left out of the score means as it is out of the trace rollup, before
// retention deletes it, so an experiment's summary agrees with its traces.
func TestTraceScoreMeansLeaveOutExpiredScores(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	end := now.Add(time.Second)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: "t1", SpanID: "root", Source: TraceSourceBraintrust, Name: "root", Kind: TraceSpanKindTask, StartTime: now, EndTime: &end}}))
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
		{ID: "live", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(1.0), Source: "sdk"},
		{ID: "later", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(1.0), Source: "sdk", ExpiresAt: &future},
		{ID: "expired", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(0.0), Source: "sdk", ExpiresAt: &past},
	}))
	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"acc": 1}, trace.ScoresParsed)
	means, err := store.GetTraceScoreMeans(ctx, TraceFilters{ProjectIDs: []string{"p1"}})
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"acc": 1}, means, "the expired score is left out; one with no expiry or a later one is kept")
}

// TestTraceScoreMeansKeepProjectsApart pins that a trace is identified by its project and its id:
// the same trace id in two projects is two traces, for the scores a trace admits and for the mean
// of each trace's own mean.
func TestTraceScoreMeansKeepProjectsApart(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	end := now.Add(time.Second)
	for project, experiment := range map[string]string{"p1": "e1", "p2": "e2"} {
		require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: project, TraceID: "shared", SpanID: "root", Source: TraceSourceBraintrust, Name: "root", Kind: TraceSpanKindTask, StartTime: now, EndTime: &end, ExperimentID: experiment}}))
		_, err := store.RecomputeTraceRollup(ctx, project, "shared")
		require.NoError(t, err)
	}
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
		{ID: "a", ProjectID: "p1", TraceID: "shared", Name: "acc", Value: new(0.0), Source: "sdk"},
		{ID: "b", ProjectID: "p1", TraceID: "shared", Name: "acc", Value: new(0.0), Source: "sdk"},
		{ID: "c", ProjectID: "p1", TraceID: "shared", Name: "acc", Value: new(0.0), Source: "sdk"},
		{ID: "d", ProjectID: "p2", TraceID: "shared", Name: "acc", Value: new(1.0), Source: "sdk"},
	}))
	means, err := store.GetTraceScoreMeans(ctx, TraceFilters{ProjectIDs: []string{"p1", "p2"}, ExperimentID: "e1"})
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"acc": 0}, means, "p2/shared fails the experiment filter, so its score is not admitted through p1/shared")
	means, err = store.GetTraceScoreMeans(ctx, TraceFilters{ProjectIDs: []string{"p1", "p2"}})
	require.NoError(t, err)
	assert.InDelta(t, 0.5, means["acc"], 1e-9, "the mean of the two traces' means, not of the four scores")
}

// TestTraceCommentsRoundTrip pins comments: listed oldest first, removed by id.
func TestTraceCommentsRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "c2", ProjectID: "p1", TraceID: "t1", Text: "second", Source: "human", CreatedAt: now.Add(time.Second)}))
	require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "c1", ProjectID: "p1", TraceID: "t1", SpanID: "s1", Text: "first", Source: "sdk", CreatedAt: now}))
	comments, err := store.ListTraceComments(ctx, "p1", "t1")
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, "first", comments[0].Text)
	require.NoError(t, store.DeleteTraceComment(ctx, "p1", "c1"))
	comments, err = store.ListTraceComments(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, comments, 1)
}

// TestTraceUploadLifecycle pins uploads: created pending, completed with bytes, found by id.
func TestTraceUploadLifecycle(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "u1", ProjectID: "p1", Source: TraceSourceBraintrust, Status: TraceUploadStatusPending, ContentType: "image/png"}))
	_, err := store.FindTraceUpload(ctx, "missing")
	assert.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, store.CompleteTraceUpload(ctx, "u1", TraceUploadStatusDone, "", []byte("png-bytes")))
	upload, err := store.FindTraceUpload(ctx, "u1")
	require.NoError(t, err)
	assert.Equal(t, TraceUploadStatusDone, upload.Status)
	assert.Equal(t, []byte("png-bytes"), upload.Data)
	assert.Equal(t, int64(9), upload.SizeBytes)
	assert.ErrorIs(t, store.CompleteTraceUpload(ctx, "missing", TraceUploadStatusDone, "", nil), ErrNotFound)
}

// TestCompleteTraceUploadDoesNotRecreateASweptUpload pins that a completion racing the retention
// sweep does not bring the expired upload back: the row is gone between the read and the write.
func TestCompleteTraceUploadDoesNotRecreateASweptUpload(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "u1", ProjectID: "p1", Source: TraceSourceBraintrust}))
	fired := false
	var sweepErr error
	require.NoError(t, store.db.Callback().Query().After("gorm:query").Register("sweep_after_upload_read", func(tx *gorm.DB) {
		if fired || tx.Statement.Table != "trace_uploads" {
			return
		}
		fired = true
		sweepErr = tx.Session(&gorm.Session{NewDB: true}).Exec("DELETE FROM trace_uploads WHERE id = 'u1'").Error
	}))
	t.Cleanup(func() { _ = store.db.Callback().Query().Remove("sweep_after_upload_read") })
	err := store.CompleteTraceUpload(ctx, "u1", TraceUploadStatusDone, "", []byte("bytes"))
	require.True(t, fired)
	require.NoError(t, sweepErr)
	assert.ErrorIs(t, err, ErrNotFound, "the completion finds the upload gone")
	_, err = store.FindTraceUpload(ctx, "u1")
	assert.ErrorIs(t, err, ErrNotFound, "the swept upload is not recreated with its bytes")
}

// TestTraceRetentionDeletesOnlyExpiredRows pins per-row retention: a row past its own expires_at is
// deleted, a row with a later expiry or none is kept, and scores, comments and links go with their
// trace.
func TestTraceRetentionDeletesOnlyExpiredRows(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	// The recompute runs before "old" expires, as it does in production; the sweep runs after.
	soon, sweep, future := now.Add(time.Hour), now.Add(2*time.Hour), now.Add(3*time.Hour)
	for _, tc := range []struct {
		trace   string
		expires *time.Time
	}{{"old", &soon}, {"new", &future}, {"forever", nil}} {
		_, err := store.BatchCreateTraceSpanParts(ctx, []*TraceSpanPart{{ProjectID: "p1", TraceID: tc.trace, SpanID: "s", Source: TraceSourceOTel, Payload: tc.trace, ExpiresAt: tc.expires}})
		require.NoError(t, err)
		require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: tc.trace, SpanID: "s", Source: TraceSourceOTel, StartTime: now, ExpiresAt: tc.expires}}))
		require.NoError(t, store.CreateTraceSpanLinks(ctx, []*TraceSpanLink{{ProjectID: "p1", TraceID: tc.trace, SpanID: "s", LogKind: TraceLinkedLogKindLLM, LogID: "log-" + tc.trace, Method: "header"}}))
		require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "score-" + tc.trace, ProjectID: "p1", TraceID: tc.trace, Name: "n", Value: new(1.0), Source: "sdk"}}))
		require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "comment-" + tc.trace, ProjectID: "p1", TraceID: tc.trace, Text: "x", Source: "human"}))
		_, err = store.RecomputeTraceRollup(ctx, "p1", tc.trace)
		require.NoError(t, err)
	}
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "u-old", ProjectID: "p1", Source: TraceSourceOTel, Status: TraceUploadStatusDone, ExpiresAt: &soon}))
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "u-new", ProjectID: "p1", Source: TraceSourceOTel, Status: TraceUploadStatusDone, ExpiresAt: &future}))

	deleted, err := store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(7), deleted, "one part, span, trace, link, score, comment and upload")
	again, err := store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
	require.NoError(t, err)
	assert.Zero(t, again)

	for _, kept := range []string{"new", "forever"} {
		spans, err := store.ListTraceSpans(ctx, "p1", kept)
		require.NoError(t, err)
		assert.Len(t, spans, 1, kept)
		scores, err := store.ListTraceScores(ctx, "p1", kept)
		require.NoError(t, err)
		assert.Len(t, scores, 1, kept)
	}
	_, err = store.FindTrace(ctx, "p1", "old")
	assert.ErrorIs(t, err, ErrNotFound)
	links, err := store.ListTraceSpanLinks(ctx, "p1", "old")
	require.NoError(t, err)
	assert.Empty(t, links)
	_, err = store.FindTraceUpload(ctx, "u-old")
	assert.ErrorIs(t, err, ErrNotFound)
}

// TestDeleteTraceRemovesEveryRowOfTheTrace pins deletion: parts, spans, links, scores, comments and
// the rollup row all go, and another trace of the same project is untouched.
func TestDeleteTraceRemovesEveryRowOfTheTrace(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, trace := range []string{"gone", "kept"} {
		_, err := store.BatchCreateTraceSpanParts(ctx, []*TraceSpanPart{{ProjectID: "p1", TraceID: trace, SpanID: "s", Source: TraceSourceOTel, Payload: trace}})
		require.NoError(t, err)
		require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: trace, SpanID: "s", Source: TraceSourceOTel, StartTime: now}}))
		require.NoError(t, store.CreateTraceSpanLinks(ctx, []*TraceSpanLink{{ProjectID: "p1", TraceID: trace, SpanID: "s", LogKind: TraceLinkedLogKindLLM, LogID: "l-" + trace, Method: "header"}}))
		require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "sc-" + trace, ProjectID: "p1", TraceID: trace, Name: "n", Value: new(1.0), Source: "sdk"}}))
		require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "c-" + trace, ProjectID: "p1", TraceID: trace, Text: "x", Source: "human"}))
		_, err = store.RecomputeTraceRollup(ctx, "p1", trace)
		require.NoError(t, err)
	}
	require.NoError(t, store.DeleteTraces(ctx, []TraceKey{{ProjectID: "p1", TraceID: "gone"}}))
	_, err := store.FindTrace(ctx, "p1", "gone")
	assert.ErrorIs(t, err, ErrNotFound)
	for _, model := range []any{&TraceSpanPart{}, &TraceSpan{}, &TraceSpanLink{}, &Trace{}, &TraceScore{}, &TraceComment{}} {
		var count int64
		require.NoError(t, store.db.Model(model).Where("trace_id = ?", "gone").Count(&count).Error)
		assert.Zero(t, count, "%T", model)
		require.NoError(t, store.db.Model(model).Where("trace_id = ?", "kept").Count(&count).Error)
		assert.Equal(t, int64(1), count, "%T", model)
	}
}

// assertAnnotationsKeepTheExpiryTheyAreWrittenWith pins that a score or comment keeps the expiry
// its writer gave it, from the project's retention, whether it arrives before its trace's first
// rollup or after it: a recompute writes no annotation row, and no annotation takes its trace's
// expiry. A nil expiry, a project kept forever, stays nil.
func assertAnnotationsKeepTheExpiryTheyAreWrittenWith(t *testing.T, store *RDBLogStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	traceID := fmt.Sprintf("annotation-expiry-%d", now.UnixNano())
	spanExpiry, annotationExpiry := now.Add(time.Hour), now.Add(2*time.Hour)
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
		{ID: traceID + "-early", ProjectID: "p1", TraceID: traceID, Name: "n", Value: new(1.0), Source: TraceAuthorSDK, ExpiresAt: &annotationExpiry},
		{ID: traceID + "-early-forever", ProjectID: "p1", TraceID: traceID, Name: "n", Value: new(1.0), Source: TraceAuthorSDK},
	}))
	require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: traceID + "-early", ProjectID: "p1", TraceID: traceID, Text: "early", Source: TraceAuthorSDK, ExpiresAt: &annotationExpiry}))
	require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: traceID + "-early-forever", ProjectID: "p1", TraceID: traceID, Text: "early", Source: TraceAuthorSDK}))
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: traceID, SpanID: "s", Source: TraceSourceOTel, StartTime: now, ExpiresAt: &spanExpiry}}))

	var writes []string
	record := func(db *gorm.DB) {
		sql := db.Statement.SQL.String()
		for _, table := range []string{"trace_scores", "trace_comments"} {
			if db.Statement.Table == table || strings.HasPrefix(sql, "UPDATE "+table) || strings.HasPrefix(sql, "INSERT INTO "+table) {
				writes = append(writes, table)
			}
		}
	}
	require.NoError(t, store.db.Callback().Create().Before("gorm:create").Register("record_annotation_create", record))
	require.NoError(t, store.db.Callback().Update().Before("gorm:update").Register("record_annotation_update", record))
	require.NoError(t, store.db.Callback().Raw().After("gorm:raw").Register("record_annotation_raw", record))
	t.Cleanup(func() {
		_ = store.db.Callback().Create().Remove("record_annotation_create")
		_ = store.db.Callback().Update().Remove("record_annotation_update")
		_ = store.db.Callback().Raw().Remove("record_annotation_raw")
	})
	trace, err := store.RecomputeTraceRollup(ctx, "p1", traceID)
	require.NoError(t, err)
	require.NotNil(t, trace.ExpiresAt)
	assert.Empty(t, writes, "a recompute writes no score or comment row")
	require.NoError(t, store.db.Callback().Create().Remove("record_annotation_create"))
	require.NoError(t, store.db.Callback().Update().Remove("record_annotation_update"))
	require.NoError(t, store.db.Callback().Raw().Remove("record_annotation_raw"))

	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: traceID + "-late-forever", ProjectID: "p1", TraceID: traceID, Name: "n", Value: new(1.0), Source: TraceAuthorSDK}}))
	require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: traceID + "-late-forever", ProjectID: "p1", TraceID: traceID, Text: "late", Source: TraceAuthorSDK}))

	want := map[string]*time.Time{traceID + "-early": &annotationExpiry, traceID + "-early-forever": nil, traceID + "-late-forever": nil}
	scores, err := store.ListTraceScores(ctx, "p1", traceID)
	require.NoError(t, err)
	require.Len(t, scores, 3)
	for _, score := range scores {
		assertExpiry(t, want[score.ID], score.ExpiresAt, "score "+score.ID)
	}
	comments, err := store.ListTraceComments(ctx, "p1", traceID)
	require.NoError(t, err)
	require.Len(t, comments, 3)
	for _, comment := range comments {
		assertExpiry(t, want[comment.ID], comment.ExpiresAt, "comment "+comment.ID)
	}
}

// assertExpiry checks a stored expiry against the expected one, nil meaning kept forever.
func assertExpiry(t *testing.T, want, got *time.Time, row string) {
	t.Helper()
	if want == nil {
		assert.Nil(t, got, "%s keeps no expiry", row)
		return
	}
	if assert.NotNil(t, got, "%s keeps its expiry", row) {
		assert.True(t, got.Equal(*want), "%s expires %s, want %s", row, got, want)
	}
}

// TestAnnotationsKeepTheExpiryTheyAreWrittenWith runs the annotation expiry rule on SQLite and Postgres.
func TestAnnotationsKeepTheExpiryTheyAreWrittenWith(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { assertAnnotationsKeepTheExpiryTheyAreWrittenWith(t, newTraceTestStore(t)) })
	t.Run("postgres", func(t *testing.T) { assertAnnotationsKeepTheExpiryTheyAreWrittenWith(t, newPostgresTraceTestStore(t)) })
}

// assertAnSDKScoreDoesNotReplaceAReviewersScore pins that a score from an SDK or an evaluator
// sent with the id of a reviewer's score is skipped, also when it names another trace, while the
// rest of its batch is written and a reviewer's own edit still replaces the score.
func assertAnSDKScoreDoesNotReplaceAReviewersScore(t *testing.T, store *RDBLogStore) {
	ctx := context.Background()
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "review", ProjectID: "p1", TraceID: "t1", Name: "q", Value: new(1.0), Source: TraceAuthorHuman, Author: "alice"}}))
	// assertReviewKept checks the reviewer's score is as written and sits on t1 alone.
	assertReviewKept := func(step string) {
		t.Helper()
		scores, err := store.ListTraceScores(ctx, "p1", "t1")
		require.NoError(t, err, step)
		var review *TraceScore
		for _, score := range scores {
			if score.ID == "review" {
				review = score
			}
		}
		require.NotNil(t, review, step+": the reviewer's score stays on its trace")
		assert.Equal(t, TraceAuthorHuman, review.Source, step)
		assert.Equal(t, 1.0, *review.Value, step)
		moved, err := store.ListTraceScores(ctx, "p1", "t2")
		require.NoError(t, err, step)
		assert.Empty(t, moved, step+": the reviewer's score is not moved to another trace")
	}
	// Each source is written in a call of its own: a batch keeps one score per id.
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "review", ProjectID: "p1", TraceID: "t1", Name: "q", Value: new(0.0), Source: TraceAuthorSDK}}))
	assertReviewKept("an SDK score")
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "review", ProjectID: "p1", TraceID: "t2", Name: "q", Value: new(0.0), Source: TraceAuthorEvaluator}}))
	assertReviewKept("an evaluator score on another trace")
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
		{ID: "review", ProjectID: "p1", TraceID: "t2", Name: "q", Value: new(0.0), Source: TraceAuthorSDK},
		{ID: "sdk", ProjectID: "p1", TraceID: "t1", Name: "auto", Value: new(0.5), Source: TraceAuthorSDK},
	}))
	assertReviewKept("a batch")
	scores, err := store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	byID := map[string]*TraceScore{}
	for _, score := range scores {
		byID[score.ID] = score
	}
	assert.Contains(t, byID, "sdk", "the rest of the batch is written")

	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "review", ProjectID: "p1", TraceID: "t1", Name: "q", Value: new(2.0), Source: TraceAuthorHuman, Author: "alice"}}))
	scores, err = store.ListTraceScores(ctx, "p1", "t1")
	require.NoError(t, err)
	var edited *TraceScore
	for _, score := range scores {
		if score.ID == "review" {
			edited = score
		}
	}
	require.NotNil(t, edited, "the edited score stays on its trace")
	require.NotNil(t, edited.Value)
	assert.Equal(t, 2.0, *edited.Value, "a reviewer's edit replaces the score")
}

// TestAnSDKScoreDoesNotReplaceAReviewersScore runs the human-score guard on SQLite and Postgres.
func TestAnSDKScoreDoesNotReplaceAReviewersScore(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { assertAnSDKScoreDoesNotReplaceAReviewersScore(t, newTraceTestStore(t)) })
	t.Run("postgres", func(t *testing.T) { assertAnSDKScoreDoesNotReplaceAReviewersScore(t, newPostgresTraceTestStore(t)) })
}

// TestAnAnnotationOfATraceThatNeverGetsARollupExpires pins that a score or comment written before
// its trace's first rollup is swept at its own expiry when every span expired before a rollup was
// ever built.
func TestAnAnnotationOfATraceThatNeverGetsARollupExpires(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	past, soon, sweep := now.Add(-time.Hour), now.Add(time.Hour), now.Add(2*time.Hour)
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "s", ProjectID: "p1", TraceID: "t", Name: "n", Value: new(1.0), Source: TraceAuthorSDK, ExpiresAt: &soon}}))
	require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "c", ProjectID: "p1", TraceID: "t", Text: "x", Source: TraceAuthorSDK, ExpiresAt: &soon}))
	seedTraceSpan(t, store, "t", "s", now, &past)
	_, err := store.RecomputeTraceRollup(ctx, "p1", "t")
	require.NoError(t, err)
	_, err = store.FindTrace(ctx, "p1", "t")
	require.ErrorIs(t, err, ErrNotFound, "no rollup is built from expired spans")
	for range 3 {
		_, err = store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
		require.NoError(t, err)
	}
	scores, err := store.ListTraceScores(ctx, "p1", "t")
	require.NoError(t, err)
	assert.Empty(t, scores)
	comments, err := store.ListTraceComments(ctx, "p1", "t")
	require.NoError(t, err)
	assert.Empty(t, comments)
}

// TestUpsertTraceScoresCollapsesDuplicateIDs pins that one call naming the same score twice stores
// the last one. Postgres rejects a multi-row ON CONFLICT that touches one row twice, and AddScores
// derives one id for two id-less scores with the same trace, span, name and source.
func TestUpsertTraceScoresCollapsesDuplicateIDs(t *testing.T) {
	stores := map[string]func(*testing.T) *RDBLogStore{"sqlite": func(t *testing.T) *RDBLogStore { return newTraceTestStore(t) }, "postgres": newPostgresTraceTestStore}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := open(t)
			require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
				{ID: "dup", ProjectID: "p1", TraceID: "t", Name: "n", Value: new(1.0), Source: TraceAuthorSDK},
				{ID: "other", ProjectID: "p1", TraceID: "t", Name: "m", Value: new(5.0), Source: TraceAuthorSDK},
				{ID: "dup", ProjectID: "p1", TraceID: "t", Name: "n", Value: new(2.0), Source: TraceAuthorSDK},
				{ID: "dup", ProjectID: "p2", TraceID: "t", Name: "n", Value: new(3.0), Source: TraceAuthorSDK},
			}))
			scores, err := store.ListTraceScores(ctx, "p1", "t")
			require.NoError(t, err)
			values := map[string]float64{}
			for _, score := range scores {
				values[score.ID] = *score.Value
			}
			assert.Equal(t, map[string]float64{"dup": 2.0, "other": 5.0}, values, "one row per id, the last one wins")
			other, err := store.ListTraceScores(ctx, "p2", "t")
			require.NoError(t, err)
			require.Len(t, other, 1, "the same id in another project is its own row")
			assert.Equal(t, 3.0, *other[0].Value)
		})
	}
}

// assertPastNextExpiryMarksPage pins that one retention pass queues every trace whose next expiry
// has passed, not only the first page: ClickHouse runs retention once a day, so a single page would
// build a backlog that never drains. Two traces share an expiry to cover the cursor's tie-break.
func assertPastNextExpiryMarksPage(t *testing.T, store *RDBLogStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	prefix := fmt.Sprintf("paged-%d-", now.UnixNano())
	expiries := []time.Duration{-5 * time.Hour, -4*time.Hour - 300*time.Millisecond, -4*time.Hour - 300*time.Millisecond, -3*time.Hour + 250*time.Millisecond, -time.Minute}
	want := map[string]bool{}
	for i, offset := range expiries {
		next := now.Add(offset)
		traceID := fmt.Sprintf("%s%d", prefix, i)
		want[traceID] = true
		require.NoError(t, store.db.Create(&Trace{ProjectID: "p1", TraceID: traceID, StartTime: now, NextExpiry: &next}).Error)
	}
	require.NoError(t, store.markTracesPastNextExpiry(ctx, now, 2))
	// The read is scoped to this run's traces: marks left by earlier runs must not crowd them out.
	var marks []TraceDirtyMark
	require.NoError(t, store.db.WithContext(ctx).Where("dirty = ? AND project_id = ? AND trace_id LIKE ?", true, "p1", prefix+"%").Find(&marks).Error)
	got := map[string]bool{}
	for _, mark := range marks {
		got[mark.TraceID] = true
	}
	assert.Equal(t, want, got, "every overdue trace is queued in one pass")
}

func TestMarkTracesPastNextExpiryPages(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { assertPastNextExpiryMarksPage(t, newTraceTestStore(t)) })
	t.Run("postgres", func(t *testing.T) { assertPastNextExpiryMarksPage(t, newPostgresTraceTestStore(t)) })
}

// seedTraceSpan stores one span (and its part) with the given expiry.
func seedTraceSpan(t *testing.T, store *RDBLogStore, trace, span string, at time.Time, expires *time.Time) {
	t.Helper()
	ctx := context.Background()
	_, err := store.BatchCreateTraceSpanParts(ctx, []*TraceSpanPart{{ProjectID: "p1", TraceID: trace, SpanID: span, Source: TraceSourceOTel, Payload: span, ExpiresAt: expires}})
	require.NoError(t, err)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: trace, SpanID: span, Source: TraceSourceOTel, StartTime: at, ExpiresAt: expires}}))
}

// Retention goes by each row's own expiry, in bounded batches, and never removes a row
// that has not expired: not a span that arrived after the trace was picked, not a score
// that outlives its trace, and an expired span is removed even from a trace kept forever.
func TestTraceRetentionGoesByEachRowsOwnExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	past := now.Add(-time.Hour)

	t.Run("a span that arrives before the rollup catches up survives", func(t *testing.T) {
		store := newTraceTestStore(t)
		soon, sweep, later := now.Add(time.Hour), now.Add(2*time.Hour), now.Add(3*time.Hour)
		seedTraceSpan(t, store, "t", "old", now, &soon)
		_, err := store.RecomputeTraceRollup(ctx, "p1", "t")
		require.NoError(t, err)
		seedTraceSpan(t, store, "t", "late", now, &later) // the rollup still says "expired" at the sweep

		_, err = store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
		require.NoError(t, err)
		spans, err := store.ListTraceSpans(ctx, "p1", "t")
		require.NoError(t, err)
		require.Len(t, spans, 1, "only the expired span goes")
		assert.Equal(t, "late", spans[0].SpanID)
		_, err = store.FindTrace(ctx, "p1", "t")
		assert.NoError(t, err, "the rollup stays while the trace has spans")
	})

	t.Run("a large trace drains in bounded batches", func(t *testing.T) {
		store := newTraceTestStore(t)
		const batch = 10
		soon, sweep := now.Add(time.Hour), now.Add(2*time.Hour)
		for i := range 3 * batch {
			seedTraceSpan(t, store, "big", fmt.Sprintf("s%02d", i), now, &soon)
		}
		_, err := store.RecomputeTraceRollup(ctx, "p1", "big")
		require.NoError(t, err)
		_, err = store.FindTrace(ctx, "p1", "big")
		require.NoError(t, err, "the rollup exists before the spans expire")

		for range 3 {
			before, err := store.ListTraceSpans(ctx, "p1", "big")
			require.NoError(t, err)
			deleted, err := store.DeleteExpiredTraceRowsBatch(ctx, sweep, batch)
			require.NoError(t, err)
			assert.LessOrEqual(t, deleted, int64(batch), "a batch reports at most its size, or the drain stops early")
			after, err := store.ListTraceSpans(ctx, "p1", "big")
			require.NoError(t, err)
			assert.GreaterOrEqual(t, len(after), len(before)-batch, "a batch deletes at most its size of spans")
		}
		// Drive the drain as the cleaner does: it stops at the first batch that deletes nothing.
		for range 10 {
			deleted, err := store.DeleteExpiredTraceRowsBatch(ctx, sweep, batch)
			require.NoError(t, err)
			if deleted == 0 {
				break
			}
		}
		spans, err := store.ListTraceSpans(ctx, "p1", "big")
		require.NoError(t, err)
		assert.Empty(t, spans)
		_, err = store.FindTrace(ctx, "p1", "big")
		assert.ErrorIs(t, err, ErrNotFound, "the rollup goes once its spans are gone")
	})

	t.Run("a score that outlives its trace stays", func(t *testing.T) {
		store := newTraceTestStore(t)
		spanExpiry, sweep, scoreExpiry := now.Add(time.Hour), now.Add(2*time.Hour), now.Add(3*time.Hour)
		seedTraceSpan(t, store, "t", "s", now, &spanExpiry)
		require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "keep", ProjectID: "p1", TraceID: "t", Name: "n", Value: new(1.0), Source: "human", ExpiresAt: &scoreExpiry}}))
		_, err := store.RecomputeTraceRollup(ctx, "p1", "t")
		require.NoError(t, err)
		_, err = store.FindTrace(ctx, "p1", "t")
		require.NoError(t, err, "the rollup exists before the sweep")

		for range 3 {
			_, err = store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
			require.NoError(t, err)
		}
		_, err = store.FindTrace(ctx, "p1", "t")
		assert.ErrorIs(t, err, ErrNotFound, "the expired rollup goes")
		scores, err := store.ListTraceScores(ctx, "p1", "t")
		require.NoError(t, err)
		assert.Len(t, scores, 1, "the score has its own expiry")
	})

	t.Run("an expired span goes even from a trace kept forever", func(t *testing.T) {
		store := newTraceTestStore(t)
		seedTraceSpan(t, store, "t", "forever", now, nil)
		seedTraceSpan(t, store, "t", "expired", now, &past)
		_, err := store.RecomputeTraceRollup(ctx, "p1", "t")
		require.NoError(t, err)
		before, err := store.ListDirtyTraces(ctx, 10)
		require.NoError(t, err)
		require.Empty(t, before, "nothing is waiting to be recomputed yet")

		_, err = store.DeleteExpiredTraceRowsBatch(ctx, now, 100)
		require.NoError(t, err)
		spans, err := store.ListTraceSpans(ctx, "p1", "t")
		require.NoError(t, err)
		require.Len(t, spans, 1)
		assert.Equal(t, "forever", spans[0].SpanID)
		dirty, err := store.ListDirtyTraces(ctx, 10)
		require.NoError(t, err)
		require.Len(t, dirty, 1, "the trace that lost a span is recomputed")
		assert.Equal(t, "t", dirty[0].TraceID)
	})
}

// Retention and rollups keep a deleted or expired trace gone, write each trace's cleanup as one
// unit, and mark a trace for a recompute whenever something counted in it expires.
func TestTraceRetentionCleanupIsWhole(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	dirty := func(t *testing.T, store *RDBLogStore, traceID string) bool {
		t.Helper()
		marks, err := store.ListDirtyTraces(ctx, 100)
		require.NoError(t, err)
		for _, mark := range marks {
			if mark.TraceID == traceID {
				return true
			}
		}
		return false
	}

	t.Run("a recompute of a trace with no spans left does not bring its rollup back", func(t *testing.T) {
		store := newTraceTestStore(t)
		soon, sweep := now.Add(time.Hour), now.Add(2*time.Hour)
		seedTraceSpan(t, store, "gone", "s", now, &soon)
		_, err := store.RecomputeTraceRollup(ctx, "p1", "gone")
		require.NoError(t, err)
		_, err = store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
		require.NoError(t, err)
		_, err = store.RecomputeTraceRollup(ctx, "p1", "gone") // the worker's pass for the dirty mark
		require.NoError(t, err)
		_, err = store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
		require.NoError(t, err)
		_, err = store.FindTrace(ctx, "p1", "gone")
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("a score or comment id is scoped to its project", func(t *testing.T) {
		store := newTraceTestStore(t)
		for _, project := range []string{"pa", "pb"} {
			require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "same", ProjectID: project, TraceID: "t", Name: "n", Value: new(1.0), Source: TraceAuthorSDK, ExpiresAt: &future}}))
			require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "same", ProjectID: project, TraceID: "t", Text: project, Source: TraceAuthorSDK, ExpiresAt: &future}))
		}
		scores, err := store.ListTraceScores(ctx, "pa", "t")
		require.NoError(t, err)
		assert.Len(t, scores, 1, "project B's write does not move project A's score")
		comments, err := store.ListTraceComments(ctx, "pa", "t")
		require.NoError(t, err)
		assert.Len(t, comments, 1)
	})

	t.Run("an expired comment does not take another project's comment with the same id", func(t *testing.T) {
		store := newTraceTestStore(t)
		require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "same", ProjectID: "pa", TraceID: "t", Text: "old", Source: TraceAuthorHuman, ExpiresAt: &past}))
		require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "same", ProjectID: "pb", TraceID: "t", Text: "live", Source: TraceAuthorHuman, ExpiresAt: &future}))
		_, err := store.DeleteExpiredTraceRowsBatch(ctx, now, 1)
		require.NoError(t, err)
		gone, err := store.ListTraceComments(ctx, "pa", "t")
		require.NoError(t, err)
		assert.Empty(t, gone, "the expired comment goes")
		kept, err := store.ListTraceComments(ctx, "pb", "t")
		require.NoError(t, err)
		assert.Len(t, kept, 1, "project B's unexpired comment with the same id stays")
	})

	t.Run("an expired score marks its trace for a recompute", func(t *testing.T) {
		store := newTraceTestStore(t)
		soon, cutoff := now.Add(30*time.Minute), now.Add(45*time.Minute)
		seedTraceSpan(t, store, "scored", "s", now, &future)
		require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
			{ID: "low", ProjectID: "p1", TraceID: "scored", Name: "accuracy", Value: new(0.0), Source: TraceAuthorSDK, ExpiresAt: &soon},
			{ID: "high", ProjectID: "p1", TraceID: "scored", Name: "accuracy", Value: new(1.0), Source: TraceAuthorSDK, ExpiresAt: &future},
		}))
		_, err := store.RecomputeTraceRollup(ctx, "p1", "scored")
		require.NoError(t, err)
		before, err := store.FindTrace(ctx, "p1", "scored")
		require.NoError(t, err)
		assert.Equal(t, 0.5, before.ScoresParsed["accuracy"], "the rollup counts the score that has not expired yet")
		marks, err := store.ListDirtyTraces(ctx, 100)
		require.NoError(t, err)
		for _, mark := range marks {
			require.NoError(t, store.ClearTraceDirty(ctx, mark))
		}
		require.False(t, dirty(t, store, "scored"))
		deleted, err := store.deleteExpiredScoresBatch(ctx, cutoff, 100)
		require.NoError(t, err)
		assert.Equal(t, int64(1), deleted)
		scores, err := store.ListTraceScores(ctx, "p1", "scored")
		require.NoError(t, err)
		require.Len(t, scores, 1)
		assert.Equal(t, "high", scores[0].ID)
		assert.True(t, dirty(t, store, "scored"), "the score sweep marks the trace whose rollup counted the score")
		_, err = store.RecomputeTraceRollup(ctx, "p1", "scored")
		require.NoError(t, err)
		stored, err := store.FindTrace(ctx, "p1", "scored")
		require.NoError(t, err)
		assert.Equal(t, 1.0, stored.ScoresParsed["accuracy"])
	})

	t.Run("a span stored after the empty-trace check keeps its trace's scores and comments", func(t *testing.T) {
		store := newTraceTestStore(t)
		require.NoError(t, store.db.Create(&Trace{ProjectID: "p1", TraceID: "revived", StartTime: now, ExpiresAt: &past}).Error)
		require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "kept", ProjectID: "p1", TraceID: "revived", Name: "accuracy", Value: new(1.0), Source: TraceAuthorSDK}}))
		require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "kept", ProjectID: "p1", TraceID: "revived", Text: "note", Source: TraceAuthorHuman}))
		fired := false
		var spanErr error
		require.NoError(t, store.db.Callback().Raw().After("gorm:raw").Register("span_after_rollup_delete", func(tx *gorm.DB) {
			if fired || !strings.HasPrefix(tx.Statement.SQL.String(), "DELETE FROM traces ") {
				return
			}
			fired = true
			// The span commits after the rollup delete's no-span check and before the child deletes.
			spanErr = tx.Session(&gorm.Session{NewDB: true}).Create(&TraceSpan{ProjectID: "p1", TraceID: "revived", SpanID: "late", Source: TraceSourceOTel, StartTime: now}).Error
		}))
		t.Cleanup(func() { _ = store.db.Callback().Raw().Remove("span_after_rollup_delete") })

		_, err := store.deleteEmptyExpiredTraces(ctx, now, 100)
		require.NoError(t, err)
		require.True(t, fired)
		require.NoError(t, spanErr)
		scores, err := store.ListTraceScores(ctx, "p1", "revived")
		require.NoError(t, err)
		assert.Len(t, scores, 1, "a score with no expiry stays on a trace that has a span again")
		comments, err := store.ListTraceComments(ctx, "p1", "revived")
		require.NoError(t, err)
		assert.Len(t, comments, 1, "a comment with no expiry stays on a trace that has a span again")
	})

	t.Run("the empty-trace cleanup deletes scores and comments before dirty marks", func(t *testing.T) {
		store := newTraceTestStore(t)
		require.NoError(t, store.db.Create(&Trace{ProjectID: "p1", TraceID: "ordered", StartTime: now, ExpiresAt: &past}).Error)
		require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "s", ProjectID: "p1", TraceID: "ordered", Name: "accuracy", Value: new(1.0), Source: TraceAuthorSDK}}))
		require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "c", ProjectID: "p1", TraceID: "ordered", Text: "note", Source: TraceAuthorHuman}))
		require.NoError(t, store.db.Create(&TraceDirtyMark{ProjectID: "p1", TraceID: "ordered", MarkedAt: past, Dirty: true}).Error)
		var order []string
		require.NoError(t, store.db.Callback().Raw().After("gorm:raw").Register("record_cleanup_order", func(tx *gorm.DB) {
			sql := tx.Statement.SQL.String()
			for _, table := range []string{"trace_scores", "trace_comments", "trace_span_links", "trace_dirty_marks"} {
				if strings.HasPrefix(sql, "DELETE FROM "+table+" ") {
					order = append(order, table)
				}
			}
		}))
		t.Cleanup(func() { _ = store.db.Callback().Raw().Remove("record_cleanup_order") })

		deleted, err := store.deleteEmptyExpiredTraces(ctx, now, 100)
		require.NoError(t, err)
		assert.Equal(t, int64(3), deleted, "the rollup, score and comment")
		require.Equal(t, []string{"trace_scores", "trace_comments", "trace_span_links", "trace_dirty_marks"}, order,
			"every cleaner locks scores before marks")
	})

	t.Run("a delete that lands between the recompute's read and its write leaves no rollup", func(t *testing.T) {
		store := newTraceTestStore(t)
		seedTraceSpan(t, store, "raced", "s", now, nil)
		fired := false
		var deleteErr error
		require.NoError(t, store.db.Callback().Query().After("gorm:query").Register("delete_after_span_read", func(tx *gorm.DB) {
			if fired || tx.Statement.Table != "trace_spans" {
				return
			}
			fired = true
			deleteErr = store.DeleteTraces(context.Background(), []TraceKey{{ProjectID: "p1", TraceID: "raced"}})
		}))
		t.Cleanup(func() { _ = store.db.Callback().Query().Remove("delete_after_span_read") })
		_, err := store.RecomputeTraceRollup(ctx, "p1", "raced")
		require.True(t, fired)
		require.NoError(t, deleteErr)
		assert.ErrorIs(t, err, ErrNotFound, "the recompute reports the trace gone")
		_, err = store.FindTrace(ctx, "p1", "raced")
		assert.ErrorIs(t, err, ErrNotFound, "a rollup with no spans would outlive the trace forever")
	})

	t.Run("a span past its expiry is not counted before the sweep removes it", func(t *testing.T) {
		store := newTraceTestStore(t)
		require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
			{ProjectID: "p1", TraceID: "overdue", SpanID: "gone", Source: TraceSourceOTel, Kind: TraceSpanKindLLM, StartTime: now, TotalTokens: 100, ExpiresAt: &past},
			{ProjectID: "p1", TraceID: "overdue", SpanID: "kept", Source: TraceSourceOTel, Kind: TraceSpanKindLLM, StartTime: now, TotalTokens: 50},
		}))
		trace, err := store.RecomputeTraceRollup(ctx, "p1", "overdue")
		require.NoError(t, err)
		assert.Equal(t, 50, trace.TotalTokens, "the expired span is left out")
		assert.Nil(t, trace.NextExpiry)
	})

	t.Run("an expired root before a live one leaves the live root's content on the trace", func(t *testing.T) {
		store := newTraceTestStore(t)
		require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
			{ProjectID: "p1", TraceID: "roots", SpanID: "old-root", Name: "old", Source: TraceSourceOTel, StartTime: now.Add(-time.Minute), Input: `"old in"`, Output: `"old out"`, ExpiresAt: &past},
			{ProjectID: "p1", TraceID: "roots", SpanID: "live-root", Name: "live", Source: TraceSourceOTel, StartTime: now, Input: `"live in"`, Output: `"live out"`},
		}))
		trace, err := store.RecomputeTraceRollup(ctx, "p1", "roots")
		require.NoError(t, err)
		assert.Equal(t, "live-root", trace.RootSpanID)
		assert.Equal(t, `"live in"`, trace.Input)
		assert.Equal(t, `"live out"`, trace.Output)
	})

	t.Run("a span's cleanup is one write: a failed link delete keeps the span", func(t *testing.T) {
		store := newTraceTestStore(t)
		seedTraceSpan(t, store, "linked", "old", now, &past)
		seedTraceSpan(t, store, "linked", "live", now, &future)
		require.NoError(t, store.CreateTraceSpanLinks(ctx, []*TraceSpanLink{{ProjectID: "p1", TraceID: "linked", SpanID: "old", LogKind: TraceLinkedLogKindLLM, LogID: "log-1"}}))
		require.NoError(t, store.db.Exec("CREATE TRIGGER fail_link_delete BEFORE DELETE ON trace_span_links BEGIN SELECT RAISE(ABORT, 'boom'); END").Error)
		_, err := store.DeleteExpiredTraceRowsBatch(ctx, now, 100)
		require.Error(t, err)
		spans, err := store.ListTraceSpans(ctx, "p1", "linked")
		require.NoError(t, err)
		assert.Len(t, spans, 2, "the span delete rolled back with the failed link delete")
	})

	t.Run("a trace's cleanup is one write: a failed child delete keeps the rollup", func(t *testing.T) {
		store := newTraceTestStore(t)
		soon, sweep := now.Add(time.Hour), now.Add(2*time.Hour)
		seedTraceSpan(t, store, "empty", "s", now, &soon)
		_, err := store.RecomputeTraceRollup(ctx, "p1", "empty")
		require.NoError(t, err)
		require.NoError(t, store.db.Create(&TraceComment{ID: "note", ProjectID: "p1", TraceID: "empty", Text: "kept", Source: TraceAuthorHuman, CreatedAt: now}).Error)
		require.NoError(t, store.db.Exec("CREATE TRIGGER fail_comment_delete BEFORE DELETE ON trace_comments BEGIN SELECT RAISE(ABORT, 'boom'); END").Error)
		_, err = store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
		require.Error(t, err)
		_, err = store.FindTrace(ctx, "p1", "empty")
		assert.NoError(t, err, "the rollup delete rolled back with the failed comment delete")
	})

	t.Run("a mark written after the empty-trace delete stays", func(t *testing.T) {
		store := newTraceTestStore(t)
		soon, sweep := now.Add(time.Hour), now.Add(2*time.Hour)
		reborn := sweep.Add(time.Hour) // ingest stamps its mark after the cleanup's now
		seedTraceSpan(t, store, "reborn", "s", now, &soon)
		_, err := store.RecomputeTraceRollup(ctx, "p1", "reborn")
		require.NoError(t, err)
		fired := false
		var markErr error
		require.NoError(t, store.db.Callback().Raw().After("gorm:raw").Register("mark_after_trace_delete", func(tx *gorm.DB) {
			if fired || !strings.HasPrefix(tx.Statement.SQL.String(), "DELETE FROM traces ") {
				return
			}
			fired = true
			// The mark goes through the cleanup's own transaction, so it lands before the child deletes.
			markErr = dirtyMarkUpsert(tx.Session(&gorm.Session{NewDB: true})).Create(&TraceDirtyMark{ProjectID: "p1", TraceID: "reborn", Dirty: true, MarkedAt: reborn}).Error
		}))
		t.Cleanup(func() { _ = store.db.Callback().Raw().Remove("mark_after_trace_delete") })
		_, err = store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
		require.NoError(t, err)
		require.True(t, fired)
		require.NoError(t, markErr)
		var marks []TraceDirtyMark
		require.NoError(t, store.db.Where("project_id = ? AND trace_id = ?", "p1", "reborn").Find(&marks).Error)
		require.Len(t, marks, 1, "the new mark is not taken by the cleanup")
		assert.True(t, marks[0].Dirty)
		assert.True(t, marks[0].MarkedAt.Equal(reborn), "the stored mark is the one written after the delete: %s, want %s", marks[0].MarkedAt, reborn)
	})

	t.Run("a mark of a span stored after the empty-trace delete stays whatever clock stamped it", func(t *testing.T) {
		store := newTraceTestStore(t)
		soon, sweep := now.Add(time.Hour), now.Add(2*time.Hour)
		later := sweep.Add(time.Hour)
		lagging := sweep.Add(-time.Second) // a node whose clock is behind the cleanup's now
		seedTraceSpan(t, store, "laggard", "s", now, &soon)
		_, err := store.RecomputeTraceRollup(ctx, "p1", "laggard")
		require.NoError(t, err)
		fired := false
		var writeErr error
		require.NoError(t, store.db.Callback().Raw().After("gorm:raw").Register("span_after_trace_delete", func(tx *gorm.DB) {
			if fired || !strings.HasPrefix(tx.Statement.SQL.String(), "DELETE FROM traces ") {
				return
			}
			fired = true
			fresh := tx.Session(&gorm.Session{NewDB: true})
			writeErr = fresh.Create(&TraceSpan{ProjectID: "p1", TraceID: "laggard", SpanID: "new", Source: TraceSourceOTel, StartTime: now, ExpiresAt: &later}).Error
			if writeErr == nil {
				writeErr = dirtyMarkUpsert(fresh).Create(&TraceDirtyMark{ProjectID: "p1", TraceID: "laggard", Dirty: true, MarkedAt: lagging}).Error
			}
		}))
		t.Cleanup(func() { _ = store.db.Callback().Raw().Remove("span_after_trace_delete") })
		_, err = store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
		require.NoError(t, err)
		require.True(t, fired)
		require.NoError(t, writeErr)
		var marks []TraceDirtyMark
		require.NoError(t, store.db.Where("project_id = ? AND trace_id = ?", "p1", "laggard").Find(&marks).Error)
		require.Len(t, marks, 1, "the span's pending mark is not taken by the cleanup")
		assert.True(t, marks[0].Dirty)
	})

	t.Run("a score moved to another trace between pick and delete is swept under its new trace", func(t *testing.T) {
		store := newTraceTestStore(t)
		seedTraceSpan(t, store, "from", "s", now, &future)
		seedTraceSpan(t, store, "to", "s", now, &future)
		require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "moved", ProjectID: "p1", TraceID: "from", Name: "n", Value: new(1.0), Source: TraceAuthorSDK, ExpiresAt: &past}}))
		for _, traceID := range []string{"from", "to"} {
			_, err := store.RecomputeTraceRollup(ctx, "p1", traceID)
			require.NoError(t, err)
		}
		marks, err := store.ListDirtyTraces(ctx, 100)
		require.NoError(t, err)
		for _, mark := range marks {
			require.NoError(t, store.ClearTraceDirty(ctx, mark))
		}
		fired := false
		var moveErr error
		// The score is written again under another trace after the pick and before the delete.
		require.NoError(t, store.db.Callback().Raw().Before("gorm:raw").Register("move_score_after_pick", func(tx *gorm.DB) {
			if fired || !strings.HasPrefix(tx.Statement.SQL.String(), "DELETE FROM trace_scores ") {
				return
			}
			fired = true
			moveErr = tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE trace_scores SET trace_id = 'to' WHERE id = 'moved'").Error
		}))
		t.Cleanup(func() { _ = store.db.Callback().Raw().Remove("move_score_after_pick") })
		_, err = store.deleteExpiredScoresBatch(ctx, now, 100)
		require.NoError(t, err)
		require.True(t, fired)
		require.NoError(t, moveErr)
		scores, err := store.ListTraceScores(ctx, "p1", "to")
		require.NoError(t, err)
		assert.Len(t, scores, 1, "the score picked under its old trace is not deleted under its new one")
		assert.False(t, dirty(t, store, "from"), "the old trace lost no score")

		_, err = store.deleteExpiredScoresBatch(ctx, now, 100)
		require.NoError(t, err)
		scores, err = store.ListTraceScores(ctx, "p1", "to")
		require.NoError(t, err)
		assert.Empty(t, scores, "the next pass sweeps the score under its new trace")
		assert.True(t, dirty(t, store, "to"), "the trace whose rollup counted the score is recomputed")
	})

	t.Run("a link whose span arrives after the empty-trace delete stays", func(t *testing.T) {
		store := newTraceTestStore(t)
		soon, sweep := now.Add(time.Hour), now.Add(2*time.Hour)
		seedTraceSpan(t, store, "relinked", "s", now, &soon)
		_, err := store.RecomputeTraceRollup(ctx, "p1", "relinked")
		require.NoError(t, err)
		fired := false
		var ingestErr error
		require.NoError(t, store.db.Callback().Raw().After("gorm:raw").Register("link_after_trace_delete", func(tx *gorm.DB) {
			if fired || !strings.HasPrefix(tx.Statement.SQL.String(), "DELETE FROM traces ") {
				return
			}
			fired = true
			// Ingest stores a new span and its link through the cleanup's own transaction, so both
			// land after the no-span check and before the child deletes.
			db := tx.Session(&gorm.Session{NewDB: true})
			if ingestErr = db.Create(&TraceSpan{ProjectID: "p1", TraceID: "relinked", SpanID: "new", Source: TraceSourceOTel, StartTime: now}).Error; ingestErr != nil {
				return
			}
			ingestErr = db.Create(&TraceSpanLink{ProjectID: "p1", TraceID: "relinked", SpanID: "new", LogKind: TraceLinkedLogKindLLM, LogID: "log-new", Method: "header", CreatedAt: now}).Error
		}))
		t.Cleanup(func() { _ = store.db.Callback().Raw().Remove("link_after_trace_delete") })
		for range 3 {
			_, err = store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
			require.NoError(t, err)
		}
		require.True(t, fired)
		require.NoError(t, ingestErr)
		links, err := store.ListTraceSpanLinks(ctx, "p1", "relinked")
		require.NoError(t, err)
		require.Len(t, links, 1, "the new span's link is not taken by the cleanup")
		assert.Equal(t, "log-new", links[0].LogID)
	})

	t.Run("a span kept alive between pick and delete keeps its links", func(t *testing.T) {
		store := newTraceTestStore(t)
		seedTraceSpan(t, store, "refold", "s", now, &past)
		require.NoError(t, store.CreateTraceSpanLinks(ctx, []*TraceSpanLink{{ProjectID: "p1", TraceID: "refold", SpanID: "s", LogKind: TraceLinkedLogKindLLM, LogID: "log-1"}}))
		fired := false
		var refoldErr error
		// The refold lands after the pick and before the span delete.
		require.NoError(t, store.db.Callback().Raw().Before("gorm:raw").Register("refold_after_pick", func(tx *gorm.DB) {
			if fired || !strings.HasPrefix(tx.Statement.SQL.String(), "DELETE FROM trace_spans ") {
				return
			}
			fired = true
			refoldErr = tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE trace_spans SET expires_at = ? WHERE span_id = 's'", future).Error
		}))
		t.Cleanup(func() { _ = store.db.Callback().Raw().Remove("refold_after_pick") })
		_, err := store.DeleteExpiredTraceRowsBatch(ctx, now, 100)
		require.NoError(t, err)
		require.True(t, fired)
		require.NoError(t, refoldErr, "the refold lands")
		spans, err := store.ListTraceSpans(ctx, "p1", "refold")
		require.NoError(t, err)
		require.Len(t, spans, 1, "the refolded span survives the sweep")
		require.NotNil(t, spans[0].ExpiresAt)
		assert.True(t, spans[0].ExpiresAt.Equal(future), "the span keeps the refold's expiry: %s, want %s", spans[0].ExpiresAt, future)
		links, err := store.ListTraceSpanLinks(ctx, "p1", "refold")
		require.NoError(t, err)
		assert.Len(t, links, 1, "the span stayed, so its link stays")
	})
}

// TestRecomputeTraceRollupCountsOnlyModelCallsAsLLMSpans pins that a linked span is counted as a
// model call only when it is one: a tool span linked to an MCP row adds its cost but is not an LLM
// span, while an untyped span linked to a gateway model call is.
func TestRecomputeTraceRollupCountsOnlyModelCallsAsLLMSpans(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "root", Name: "agent", Kind: TraceSpanKindTask, Source: TraceSourceOTel, StartTime: start},
		{ProjectID: "p1", TraceID: "t1", SpanID: "model", ParentSpanIDsParsed: []string{"root"}, Kind: TraceSpanKindUnknown, Source: TraceSourceOTel, StartTime: start,
			LinkMethod: "header", LinkSnapshotParsed: &TraceLinkSnapshot{Model: "gpt-4o", Provider: "openai", TotalTokens: 10, Cost: new(0.002)}},
		{ProjectID: "p1", TraceID: "t1", SpanID: "tool-1", ParentSpanIDsParsed: []string{"root"}, Kind: TraceSpanKindTool, Source: TraceSourceOTel, StartTime: start,
			LinkMethod: "header", LinkSnapshotParsed: &TraceLinkSnapshot{Cost: new(0.001)}},
		{ProjectID: "p1", TraceID: "t1", SpanID: "tool-2", ParentSpanIDsParsed: []string{"root"}, Kind: TraceSpanKindTool, Source: TraceSourceOTel, StartTime: start,
			LinkMethod: "header", LinkSnapshotParsed: &TraceLinkSnapshot{Cost: new(0.001)}},
	}))
	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, 1, trace.LLMSpanCount, "only the model call is an LLM span")
	assert.Equal(t, 3, trace.LinkedSpanCount)
	require.NotNil(t, trace.Cost)
	assert.InDelta(t, 0.004, *trace.Cost, 1e-9, "linked tool calls still add their cost")
}

// assertSupersededClearRequeuesTheTrace pins the recompute queue across workers. A worker that
// clears an older mark after another worker listed a newer one may have written its older totals
// last, whichever of the two clears comes first, so a trace is left queued once both clears ran.
func assertSupersededClearRequeuesTheTrace(t *testing.T, store *RDBLogStore) {
	t.Helper()
	ctx := context.Background()
	for _, order := range []struct {
		name       string
		newerFirst bool
	}{{"newer clear first", true}, {"older clear first", false}} {
		key := TraceKey{ProjectID: "p1", TraceID: fmt.Sprintf("superseded-%d", time.Now().UnixNano())}
		pending := func() []TraceDirtyMark {
			var marks []TraceDirtyMark
			require.NoError(t, store.db.WithContext(ctx).Where("project_id = ? AND trace_id = ? AND dirty = ?", key.ProjectID, key.TraceID, true).Find(&marks).Error)
			return marks
		}
		listMark := func() DirtyTrace {
			marks := pending()
			require.Len(t, marks, 1, "the trace is queued")
			return DirtyTrace{TraceKey: key, MarkedAt: marks[0].MarkedAt}
		}
		require.NoError(t, store.MarkTracesDirty(ctx, []TraceKey{key}))
		older := listMark() // worker A picks the trace
		time.Sleep(2 * time.Millisecond)
		require.NoError(t, store.MarkTracesDirty(ctx, []TraceKey{key})) // ingest adds a span
		newer := listMark()                                             // worker B picks it again
		require.True(t, newer.MarkedAt.After(older.MarkedAt))
		if order.newerFirst {
			require.NoError(t, store.ClearTraceDirty(ctx, newer)) // B finishes first
			require.NoError(t, store.ClearTraceDirty(ctx, older)) // A's older totals may have landed last
		} else {
			require.NoError(t, store.ClearTraceDirty(ctx, older)) // A's older totals land after B's write
			require.NoError(t, store.ClearTraceDirty(ctx, newer))
		}
		assert.Len(t, pending(), 1, "%s: the trace is queued again so its totals are rebuilt from the current spans", order.name)
	}
}

func TestSupersededClearRequeuesTheTrace(t *testing.T) {
	assertSupersededClearRequeuesTheTrace(t, newTraceTestStore(t))
}

// A SQL store replaces a stored mark with the node's own time, which can be earlier than the
// mark it replaces when that node's clock runs behind. A clear of the listing the replacement
// superseded still queues the trace again, since its rollup may have landed after the
// replacement's.
func TestClearOfAMarkAnEarlierClockReplacedRequeuesTheTrace(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	t.Cleanup(func() { traceMarkClock = time.Now })
	key := TraceKey{ProjectID: "p1", TraceID: fmt.Sprintf("behind-%d", time.Now().UnixNano())}
	listed := func() DirtyTrace {
		var marks []TraceDirtyMark
		require.NoError(t, store.db.WithContext(ctx).Where("project_id = ? AND trace_id = ? AND dirty = ?", key.ProjectID, key.TraceID, true).Find(&marks).Error)
		require.Len(t, marks, 1, "the trace is queued")
		return DirtyTrace{TraceKey: key, MarkedAt: marks[0].MarkedAt}
	}
	later := time.Now().UTC()
	traceMarkClock = func() time.Time { return later }
	require.NoError(t, store.MarkTracesDirty(ctx, []TraceKey{key}))
	first := listed() // worker A picks the trace

	traceMarkClock = func() time.Time { return later.Add(-time.Hour) } // a node whose clock is behind
	require.NoError(t, store.MarkTracesDirty(ctx, []TraceKey{key}))
	second := listed() // worker B picks the replacement
	require.True(t, second.MarkedAt.Before(first.MarkedAt))

	require.NoError(t, store.ClearTraceDirty(ctx, second))
	dirty, err := store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, dirty, "the replacement's clear leaves nothing queued")
	require.NoError(t, store.ClearTraceDirty(ctx, first))
	dirty, err = store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Len(t, dirty, 1, "the clear of the superseded listing queues the trace again")
	assert.Equal(t, key, dirty[0].TraceKey)
}

// assertRecomputeRemovesAnOrphanRollup pins the repair of a rollup left with no span, as a
// recompute that raced a trace delete leaves it when its post-write check fails: the next
// recompute removes it, since a rollup with no expiry would otherwise outlive the trace forever.
func assertRecomputeRemovesAnOrphanRollup(t *testing.T, store *RDBLogStore) {
	t.Helper()
	ctx := context.Background()
	traceID := fmt.Sprintf("orphan-%d", time.Now().UnixNano())
	require.NoError(t, store.db.WithContext(ctx).Create(&Trace{ProjectID: "p1", TraceID: traceID, StartTime: time.Now().UTC()}).Error)
	_, err := store.RecomputeTraceRollup(ctx, "p1", traceID)
	require.NoError(t, err)
	_, err = store.FindTrace(ctx, "p1", traceID)
	assert.ErrorIs(t, err, ErrNotFound, "a rollup with no span left is removed")
}

func TestRecomputeRemovesAnOrphanRollup(t *testing.T) {
	assertRecomputeRemovesAnOrphanRollup(t, newTraceTestStore(t))
}

// TestExpiredRowCountsOnlyCommittedDeletes pins that a retention pass reports only deletes that
// committed: a trace whose transaction rolls back adds nothing to the count.
func TestExpiredRowCountsOnlyCommittedDeletes(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	past := now.Add(-time.Hour)
	cases := []struct {
		name  string
		seed  func(t *testing.T, store *RDBLogStore)
		last  string // the last statement of the trace's transaction
		sweep func(store *RDBLogStore, ctx context.Context) (int64, error)
	}{
		{
			name: "spans",
			seed: func(t *testing.T, store *RDBLogStore) { seedTraceSpan(t, store, "t", "s", now, &past) },
			last: "trace_dirty_marks",
			sweep: func(store *RDBLogStore, ctx context.Context) (int64, error) {
				return store.deleteExpiredSpansBatch(ctx, now, 100)
			},
		},
		{
			name: "empty traces",
			seed: func(t *testing.T, store *RDBLogStore) {
				require.NoError(t, store.db.Create(&Trace{ProjectID: "p1", TraceID: "t", StartTime: now, ExpiresAt: &past}).Error)
			},
			last: "DELETE FROM trace_dirty_marks",
			sweep: func(store *RDBLogStore, ctx context.Context) (int64, error) {
				return store.deleteEmptyExpiredTraces(ctx, now, 100)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTraceTestStore(t)
			tc.seed(t, store)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// Cancelling once the last statement ran makes the commit fail and roll back.
			cancelled := false
			cancelAfter := func(db *gorm.DB) {
				if db.Statement.Table == tc.last || strings.HasPrefix(db.Statement.SQL.String(), tc.last) {
					cancelled = true
					cancel()
				}
			}
			require.NoError(t, store.db.Callback().Raw().After("gorm:raw").Register("cancel_before_commit_raw", cancelAfter))
			require.NoError(t, store.db.Callback().Create().After("gorm:create").Register("cancel_before_commit_create", cancelAfter))
			t.Cleanup(func() {
				_ = store.db.Callback().Raw().Remove("cancel_before_commit_raw")
				_ = store.db.Callback().Create().Remove("cancel_before_commit_create")
			})
			deleted, err := tc.sweep(store, ctx)
			require.True(t, cancelled, "the transaction ran its last statement before the cancel")
			require.Error(t, err, "the commit fails")
			assert.Zero(t, deleted, "a rolled-back delete is not counted")
		})
	}
}

// TestTraceUploadBytesLiveOnTheRowWithoutAnObjectStore pins upload bytes on a SQL store: saved on
// the row, read back whole.
func TestTraceUploadBytesLiveOnTheRowWithoutAnObjectStore(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	assert.True(t, store.TraceUploadsAvailable())
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "u1", ProjectID: "p1", Source: TraceSourceLangfuse, ContentType: "image/png"}))
	require.NoError(t, store.SaveTraceUploadBytes(ctx, "u1", []byte("png")))
	upload, data, err := store.ReadTraceUploadBytes(ctx, "u1")
	require.NoError(t, err)
	assert.Equal(t, []byte("png"), data)
	assert.Equal(t, TraceUploadStatusDone, upload.Status)
	assert.ErrorIs(t, store.SaveTraceUploadBytes(ctx, "missing", []byte("x")), ErrNotFound)
}

// TestTraceUploadTakesOneFile pins the single-use upload on the SQL stores: a second completion is
// refused and leaves the first file's bytes, and an unknown upload is not found.
func TestTraceUploadTakesOneFile(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "u1", ProjectID: "p1", Source: TraceSourceBraintrust}))
	require.NoError(t, store.SaveTraceUploadBytes(ctx, "u1", []byte("first")))
	assert.ErrorIs(t, store.SaveTraceUploadBytes(ctx, "u1", []byte("second file")), ErrTraceUploadClosed)
	upload, data, err := store.ReadTraceUploadBytes(ctx, "u1")
	require.NoError(t, err)
	assert.Equal(t, []byte("first"), data)
	assert.Equal(t, int64(5), upload.SizeBytes)
	assert.ErrorIs(t, store.SaveTraceUploadBytes(ctx, "missing", []byte("x")), ErrNotFound)
}

// Clearing a link drops its expiry mark with the method and snapshot: the mark describes a link the
// span no longer has.
func TestClearingALinkDropsItsExpiryMark(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: "t", SpanID: "llm", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: time.Now()}}))
	require.NoError(t, store.UpdateTraceSpanEnrichment(ctx, "p1", "t", "llm", TraceSpanEnrichment{LinkMethod: new("fingerprint"), LinkSnapshot: &TraceLinkSnapshot{TotalTokens: 10}, LinkedLogExpired: new(true)}))
	require.NoError(t, store.UpdateTraceSpanEnrichment(ctx, "p1", "t", "llm", TraceSpanEnrichment{ClearLink: true}))
	found, err := store.FindTraceSpans(ctx, "p1", []TraceSpanKey{{TraceID: "t", SpanID: "llm"}})
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Empty(t, found[0].LinkMethod)
	assert.Nil(t, found[0].LinkSnapshotParsed)
	assert.False(t, found[0].LinkedLogExpired)
}

// The gateway rows that named a trace come back oldest first across both kinds, so a tool call
// older than a model call is listed before it.
func TestGatewayCallsOfATraceAreListedOldestFirstAcrossKinds(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	base := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, store.CreateMCPToolLog(ctx, &MCPToolLog{ID: "tool-early", TraceID: new("t1"), ToolName: "echo", Status: "success", Timestamp: base, CreatedAt: base}))
	require.NoError(t, store.db.Create(&Log{ID: "llm-late", TraceID: new("t1"), Provider: "openai", Model: "gpt", Status: "success", Timestamp: base.Add(time.Minute), CreatedAt: base.Add(time.Minute)}).Error)
	calls, err := store.FindGatewayCallsByTraceID(ctx, "t1")
	require.NoError(t, err)
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"tool-early", "llm-late"}, []string{calls[0].ID, calls[1].ID})
}

// A clearing write wins over an expiry mark sent with it: the span ends up with no link and no mark.
func TestClearingALinkIgnoresAnExpiryMarkSentWithIt(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: "t", SpanID: "llm", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: time.Now()}}))
	require.NoError(t, store.UpdateTraceSpanEnrichment(ctx, "p1", "t", "llm", TraceSpanEnrichment{LinkMethod: new("fingerprint"), LinkSnapshot: &TraceLinkSnapshot{TotalTokens: 10}}))
	require.NoError(t, store.UpdateTraceSpanEnrichment(ctx, "p1", "t", "llm", TraceSpanEnrichment{ClearLink: true, LinkedLogExpired: new(true)}))
	found, err := store.FindTraceSpans(ctx, "p1", []TraceSpanKey{{TraceID: "t", SpanID: "llm"}})
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Empty(t, found[0].LinkMethod)
	assert.False(t, found[0].LinkedLogExpired, "the expiry mark of a cleared link is not set")
}

// A score sent again under another trace moves to that trace, and the trace it left is queued for
// a rollup, so its stored score aggregate does not keep counting it.
func TestUpsertTraceScoresQueuesTheTraceAScoreLeaves(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "s", ProjectID: "p1", TraceID: "a", Name: "accuracy", Value: new(1.0), Source: "api"}}))
	dirty, err := store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, dirty, "a new score queues nothing itself")

	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "s", ProjectID: "p1", TraceID: "b", Name: "accuracy", Value: new(0.5), Source: "api"}}))
	dirty, err = store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Len(t, dirty, 1)
	assert.Equal(t, TraceKey{ProjectID: "p1", TraceID: "a"}, dirty[0].TraceKey)
	scores, err := store.ListTraceScores(ctx, "p1", "a")
	require.NoError(t, err)
	assert.Empty(t, scores)
}

// namedDialector reports another database's name over a real dialector.
type namedDialector struct {
	gorm.Dialector
	name string
}

func (d namedDialector) Name() string { return d.name }

// A row lock is a clause ClickHouse cannot run, so the score lookup asks for it on every other
// database and never on ClickHouse.
func TestLockTraceRowsSkipsClickHouse(t *testing.T) {
	store := newTraceTestStore(t)
	for name, locks := range map[string]bool{"postgres": true, "mysql": true, "sqlite": true, "clickhouse": false} {
		db := store.db.Session(&gorm.Session{})
		db.Dialector = namedDialector{Dialector: db.Dialector, name: name}
		_, has := lockTraceRows(db).Statement.Clauses["FOR"]
		assert.Equal(t, locks, has, name)
	}
}

// A score that moves is written together with the mark on the trace it left: when the mark cannot
// be written the move is undone, so the retry still finds the score under the trace it left.
func TestUpsertTraceScoresMovesAScoreOnlyWithTheMarkOfTheTraceItLeft(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "s", ProjectID: "p1", TraceID: "a", Name: "accuracy", Value: new(1.0), Source: "api"}}))
	require.NoError(t, store.db.Migrator().DropTable(&TraceDirtyMark{}))

	moved := []*TraceScore{{ID: "s", ProjectID: "p1", TraceID: "b", Name: "accuracy", Value: new(0.5), Source: "api"}}
	require.Error(t, store.UpsertTraceScores(ctx, moved))
	scores, err := store.ListTraceScores(ctx, "p1", "a")
	require.NoError(t, err)
	assert.Len(t, scores, 1, "the failed write left the score where it was")

	require.NoError(t, store.db.Migrator().CreateTable(&TraceDirtyMark{}))
	require.NoError(t, store.UpsertTraceScores(ctx, moved))
	dirty, err := store.ListDirtyTraces(ctx, 10)
	require.NoError(t, err)
	require.Len(t, dirty, 1)
	assert.Equal(t, TraceKey{ProjectID: "p1", TraceID: "a"}, dirty[0].TraceKey)
}

// An estimated cost is a fallback: it is written only where the span has no cost. A span whose SDK
// cost was committed after the enrichment read keeps that cost.
func TestEstimatedCostNeverReplacesAStoredCost(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: "t", SpanID: "sdk", Source: TraceSourceOTel, StartTime: time.Now(), Cost: new(0.5), Provider: "anthropic"}}))
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: "t", SpanID: "bare", Source: TraceSourceOTel, StartTime: time.Now()}}))

	estimate := TraceSpanEnrichment{Cost: new(9.0), CostEstimated: new(true), Provider: new("openai")}
	for _, span := range []string{"sdk", "bare"} {
		require.NoError(t, store.UpdateTraceSpanEnrichment(ctx, "p1", "t", span, estimate))
	}
	found, err := store.FindTraceSpans(ctx, "p1", []TraceSpanKey{{TraceID: "t", SpanID: "sdk"}, {TraceID: "t", SpanID: "bare"}})
	require.NoError(t, err)
	byID := map[string]*TraceSpan{}
	for _, span := range found {
		byID[span.SpanID] = span
	}
	require.NotNil(t, byID["sdk"].Cost)
	assert.Equal(t, 0.5, *byID["sdk"].Cost, "the SDK's cost stays")
	assert.False(t, byID["sdk"].CostEstimated)
	assert.Equal(t, "anthropic", byID["sdk"].Provider)
	require.NotNil(t, byID["bare"].Cost)
	assert.Equal(t, 9.0, *byID["bare"].Cost, "a span with no cost gets the estimate")
	assert.True(t, byID["bare"].CostEstimated)
}

// An estimate prices the usage it was read with. A span whose usage changed after that read is not
// given the stale price: the write reports that the span changed, so the caller prices it again.
func TestEstimatedCostIsWrittenOnlyForTheUsageItPriced(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: "t", SpanID: "llm", Kind: TraceSpanKindLLM, Source: TraceSourceOTel, StartTime: time.Now(), Model: "gpt-4o", TotalTokens: 100}}))

	found, err := store.FindTraceSpans(ctx, "p1", []TraceSpanKey{{TraceID: "t", SpanID: "llm"}})
	require.NoError(t, err)
	require.Len(t, found, 1)
	// The stale inputs match the stored span in everything but the total, so only that comparison
	// can refuse them.
	staleInputs := TraceSpanPricingInputsOf(found[0])
	staleInputs.TotalTokens = 10
	stale := TraceSpanEnrichment{Cost: new(0.1), CostEstimated: new(true), PricedFrom: &staleInputs}
	require.ErrorIs(t, store.UpdateTraceSpanEnrichment(ctx, "p1", "t", "llm", stale), ErrTraceSpanChanged)
	found, err = store.FindTraceSpans(ctx, "p1", []TraceSpanKey{{TraceID: "t", SpanID: "llm"}})
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Nil(t, found[0].Cost, "a price for other usage is not written")

	current := TraceSpanEnrichment{Cost: new(1.0), CostEstimated: new(true), PricedFrom: new(TraceSpanPricingInputsOf(found[0]))}
	require.NoError(t, store.UpdateTraceSpanEnrichment(ctx, "p1", "t", "llm", current))
	found, err = store.FindTraceSpans(ctx, "p1", []TraceSpanKey{{TraceID: "t", SpanID: "llm"}})
	require.NoError(t, err)
	require.NotNil(t, found[0].Cost)
	assert.Equal(t, 1.0, *found[0].Cost)
}

// seedTraceRollups stores three rolled-up traces across two projects for the read-side tests.
func seedTraceRollups(t *testing.T, store *RDBLogStore) time.Time {
	t.Helper()
	ctx := context.Background()
	base := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	seed := func(project, trace string, offset time.Duration, mutate func(root, llm *TraceSpan)) {
		start := base.Add(offset)
		end := start.Add(2 * time.Second)
		root := &TraceSpan{ProjectID: project, TraceID: trace, SpanID: "root", Source: TraceSourceBraintrust, Name: "agent " + trace, Kind: TraceSpanKindTask, StartTime: start, EndTime: &end, Input: "hello " + trace, SessionID: "sess-1", UserID: "u1", Environment: "prod", TagsParsed: []string{"nightly"}}
		llm := &TraceSpan{ProjectID: project, TraceID: trace, SpanID: "llm", ParentSpanIDsParsed: []string{"root"}, Source: TraceSourceBraintrust, Name: "chat", Kind: TraceSpanKindLLM, Model: "gpt-4o", StartTime: start, EndTime: &end, PromptTokens: 80, CompletionTokens: 20, TotalTokens: 100, Cost: new(0.01), SessionID: "sess-1"}
		if mutate != nil {
			mutate(root, llm)
		}
		require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{root, llm}))
		_, err := store.RecomputeTraceRollup(ctx, project, trace)
		require.NoError(t, err)
	}
	seed("p1", "t1", 0, nil)
	seed("p1", "t2", time.Hour, func(root, llm *TraceSpan) {
		llm.Status, llm.Error = TraceSpanStatusError, "rate limited"
		llm.LinkSnapshotParsed = &TraceLinkSnapshot{TotalTokens: 300, PromptTokens: 250, CompletionTokens: 50, Cost: new(0.05)}
		root.SessionID, llm.SessionID, root.TagsParsed = "sess-2", "sess-2", nil
	})
	seed("p2", "t3", 2*time.Hour, func(root, llm *TraceSpan) {
		root.Source, llm.Source, root.SessionID, llm.SessionID = TraceSourceLangfuse, TraceSourceLangfuse, "", ""
		llm.Cost, llm.Model = nil, "house-model"
	})
	return base
}

// TestSearchTracesFiltersSortsAndPages pins the trace list.
func TestSearchTracesFiltersSortsAndPages(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	base := seedTraceRollups(t, store)

	all, err := store.SearchTraces(ctx, TraceFilters{}, PaginationOptions{Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, int64(3), all.Pagination.TotalCount)
	require.Len(t, all.Traces, 2)
	assert.Equal(t, "t3", all.Traces[0].TraceID, "newest first")

	for name, tc := range map[string]struct {
		filters TraceFilters
		want    []string
	}{
		"project":     {TraceFilters{ProjectIDs: []string{"p1"}}, []string{"t2", "t1"}},
		"source":      {TraceFilters{Sources: []string{TraceSourceLangfuse}}, []string{"t3"}},
		"errors":      {TraceFilters{Status: TraceSpanStatusError}, []string{"t2"}},
		"no errors":   {TraceFilters{Status: TraceSpanStatusOK}, []string{"t3", "t1"}},
		"session":     {TraceFilters{SessionID: "sess-2"}, []string{"t2"}},
		"tag":         {TraceFilters{Tags: []string{"nightly"}}, []string{"t3", "t1"}},
		"search":      {TraceFilters{Search: "HELLO T1"}, []string{"t1"}},
		"like escape": {TraceFilters{Search: "%"}, nil},
		"time range":  {TraceFilters{StartTime: new(base.Add(30 * time.Minute)), EndTime: new(base.Add(90 * time.Minute))}, []string{"t2"}},
		"min tokens":  {TraceFilters{MinTokens: new(200)}, []string{"t2"}},
		"span model":  {TraceFilters{Models: []string{"house-model"}}, []string{"t3"}},
		"span kind":   {TraceFilters{Kinds: []string{TraceSpanKindLLM}, ProjectIDs: []string{"p2"}}, []string{"t3"}},
		"absent kind": {TraceFilters{Kinds: []string{TraceSpanKindRetriever}, ProjectIDs: []string{"p2"}}, nil},
		// Kind and model are matched on the same span, as the spans view matches them: no task
		// span runs house-model, so t3 is not a match although it has both on different spans.
		"kind and model on different spans": {TraceFilters{Kinds: []string{TraceSpanKindTask}, Models: []string{"house-model"}}, nil},
		"kind and model on one span":        {TraceFilters{Kinds: []string{TraceSpanKindLLM}, Models: []string{"house-model"}}, []string{"t3"}},
	} {
		result, err := store.SearchTraces(ctx, tc.filters, PaginationOptions{})
		require.NoError(t, err, name)
		var got []string
		for _, trace := range result.Traces {
			got = append(got, trace.TraceID)
		}
		assert.Equal(t, tc.want, got, name)
	}

	byCost, err := store.SearchTraces(ctx, TraceFilters{ProjectIDs: []string{"p1"}}, PaginationOptions{SortBy: "cost", Order: "asc"})
	require.NoError(t, err)
	assert.Equal(t, "t1", byCost.Traces[0].TraceID)

	spans, err := store.SearchTraceSpans(ctx, TraceFilters{Kinds: []string{TraceSpanKindLLM}, Models: []string{"gpt-4o"}}, PaginationOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), spans.Pagination.TotalCount)
}

// TestTraceStatsCountEachCallOnce pins the overview: a linked call is summed with the gateway's
// numbers, and the link share and unpriced count are reported.
func TestTraceStatsCountEachCallOnce(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	base := seedTraceRollups(t, store)

	stats, err := store.GetTraceStats(ctx, TraceFilters{})
	require.NoError(t, err)
	assert.Equal(t, int64(3), stats.TraceCount)
	assert.Equal(t, int64(6), stats.SpanCount)
	assert.Equal(t, int64(3), stats.LLMSpanCount)
	assert.Equal(t, int64(1), stats.LinkedSpanCount)
	assert.Equal(t, int64(1), stats.ErrorTraceCount)
	assert.Equal(t, int64(500), stats.TotalTokens, "100 + 300 from the gateway snapshot + 100")
	assert.InDelta(t, 0.06, stats.TotalCost, 1e-9)
	assert.Equal(t, int64(1), stats.UnpricedSpanCount)
	assert.InDelta(t, 2000, stats.AvgDurationMs, 1e-6)

	histogram, err := store.GetTraceHistogram(ctx, TraceFilters{StartTime: &base, EndTime: new(base.Add(3 * time.Hour))}, 3600)
	require.NoError(t, err)
	require.Len(t, histogram.Buckets, 4, "empty buckets inside the range are zero-filled")
	assert.Equal(t, int64(1), histogram.Buckets[0].Count)
	assert.Equal(t, int64(1), histogram.Buckets[1].Errors)
	assert.Zero(t, histogram.Buckets[3].Count)

	bySource, err := store.GetTraceBreakdown(ctx, TraceFilters{}, "source")
	require.NoError(t, err)
	require.Len(t, bySource, 2)
	assert.Equal(t, TraceSourceBraintrust, bySource[0].Key)
	assert.Equal(t, int64(2), bySource[0].TraceCount)
	_, err = store.GetTraceBreakdown(ctx, TraceFilters{}, "name; drop table traces")
	assert.Error(t, err)

	sessions, err := store.SearchTraceSessions(ctx, TraceFilters{}, PaginationOptions{})
	require.NoError(t, err)
	require.Len(t, sessions.Sessions, 2, "a trace with no session id is not a session")
	assert.Equal(t, "sess-2", sessions.Sessions[0].SessionID, "most recently active first")
	assert.Equal(t, int64(2), sessions.Pagination.TotalCount)

	filterData, err := store.GetTraceFilterData(ctx, []string{"p1"})
	require.NoError(t, err)
	assert.Equal(t, []string{TraceSourceBraintrust}, filterData.Sources)
	assert.Equal(t, []string{"gpt-4o"}, filterData.Models)
	assert.Equal(t, []string{TraceSpanKindLLM, TraceSpanKindTask}, filterData.Kinds)

	keys, err := store.ListProjectTraceKeys(ctx, "p1", 10)
	require.NoError(t, err)
	assert.Len(t, keys, 2)
}

// Search edge cases: a tag with a quote or a backslash matches its stored JSON form, rows that
// tie on the sort column page by their full identity, and the session count has no cap.
func TestTraceSearchEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("tags with quotes and backslashes", func(t *testing.T) {
		store := newTraceTestStore(t)
		root := &TraceSpan{ProjectID: "p1", TraceID: "t", SpanID: "root", Source: TraceSourceOTel, StartTime: time.Now(), TagsParsed: []string{`say "hi"`, `a\b`}}
		require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{root}))
		_, err := store.RecomputeTraceRollup(ctx, "p1", "t")
		require.NoError(t, err)
		for _, tag := range []string{`say "hi"`, `a\b`} {
			result, err := store.SearchTraces(ctx, TraceFilters{Tags: []string{tag}}, PaginationOptions{})
			require.NoError(t, err)
			assert.Len(t, result.Traces, 1, "tag %q", tag)
		}
	})

	t.Run("a tag matches whole elements only", func(t *testing.T) {
		store := newTraceTestStore(t)
		for trace, tags := range map[string][]string{"inside": {`prefix "admin`}, "exact": {"x", "ADMIN"}} {
			root := &TraceSpan{ProjectID: "p1", TraceID: trace, SpanID: "root", Source: TraceSourceOTel, StartTime: time.Now(), TagsParsed: tags}
			require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{root}))
			_, err := store.RecomputeTraceRollup(ctx, "p1", trace)
			require.NoError(t, err)
		}
		traces, err := store.SearchTraces(ctx, TraceFilters{Tags: []string{"admin"}}, PaginationOptions{})
		require.NoError(t, err)
		require.Len(t, traces.Traces, 1)
		assert.Equal(t, "exact", traces.Traces[0].TraceID)
		spans, err := store.SearchTraceSpans(ctx, TraceFilters{Tags: []string{"admin"}}, PaginationOptions{})
		require.NoError(t, err)
		require.Len(t, spans.Spans, 1)
		assert.Equal(t, "exact", spans.Spans[0].TraceID)
	})

	t.Run("ties page by project too", func(t *testing.T) {
		store := newTraceTestStore(t)
		at := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
		for _, project := range []string{"pa", "pb"} {
			require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: project, TraceID: "same", SpanID: "root", Source: TraceSourceOTel, StartTime: at}}))
			_, err := store.RecomputeTraceRollup(ctx, project, "same")
			require.NoError(t, err)
		}
		first := func(order string) string {
			result, err := store.SearchTraces(ctx, TraceFilters{}, PaginationOptions{Limit: 1, Order: order})
			require.NoError(t, err)
			require.Len(t, result.Traces, 1)
			return result.Traces[0].ProjectID
		}
		assert.Equal(t, "pa", first("asc"))
		assert.Equal(t, "pb", first("desc"), "the tiebreak includes the project, in the sort's direction")
	})

	t.Run("session ties page by project too", func(t *testing.T) {
		store := newTraceTestStore(t)
		at := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
		for _, project := range []string{"pa", "pb"} {
			require.NoError(t, store.db.Create(&Trace{ProjectID: project, TraceID: "t", SessionID: "same", StartTime: at}).Error)
		}
		var got []string
		for offset := range 2 {
			result, err := store.SearchTraceSessions(ctx, TraceFilters{}, PaginationOptions{Limit: 1, Offset: offset})
			require.NoError(t, err)
			require.Len(t, result.Sessions, 1)
			got = append(got, result.Sessions[0].ProjectID)
		}
		assert.Equal(t, []string{"pb", "pa"}, got, "sessions that tie on time and id are ordered by project")
	})

	t.Run("a span with no end time is in progress", func(t *testing.T) {
		store := newTraceTestStore(t)
		end := time.Now().Add(time.Second)
		require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
			{ProjectID: "p1", TraceID: "t", SpanID: "running", Source: TraceSourceOTel, StartTime: time.Now()},
			{ProjectID: "p1", TraceID: "t", SpanID: "done", Source: TraceSourceOTel, StartTime: time.Now(), EndTime: &end},
		}))
		result, err := store.SearchTraceSpans(ctx, TraceFilters{Status: "in_progress"}, PaginationOptions{})
		require.NoError(t, err)
		require.Len(t, result.Spans, 1)
		assert.Equal(t, "running", result.Spans[0].SpanID)
	})

	t.Run("the session count is exact past ten thousand", func(t *testing.T) {
		store := newTraceTestStore(t)
		traces := make([]Trace, 10_001)
		for i := range traces {
			traces[i] = Trace{ProjectID: "p1", TraceID: fmt.Sprintf("t%05d", i), SessionID: fmt.Sprintf("s%05d", i), StartTime: time.Now()}
		}
		require.NoError(t, store.db.CreateInBatches(&traces, 500).Error)
		result, err := store.SearchTraceSessions(ctx, TraceFilters{}, PaginationOptions{Limit: 1})
		require.NoError(t, err)
		assert.Equal(t, int64(10_001), result.Pagination.TotalCount)
	})
}

// A project's traces are listed from every table that holds their rows, not only from rollups:
// spans are stored before the first rollup runs, and a delete right after ingest must reach them.
func TestListProjectTraceKeysFindsTracesWithoutARollup(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: "fresh", SpanID: "s", Source: TraceSourceOTel, StartTime: time.Now()}}))
	_, err := store.BatchCreateTraceSpanParts(ctx, []*TraceSpanPart{{ProjectID: "p1", TraceID: "parts-only", SpanID: "s", Source: TraceSourceOTel, Payload: "x"}})
	require.NoError(t, err)
	keys, err := store.ListProjectTraceKeys(ctx, "p1", 10)
	require.NoError(t, err)
	var got []string
	for _, key := range keys {
		got = append(got, key.TraceID)
	}
	assert.ElementsMatch(t, []string{"fresh", "parts-only"}, got)

	// Scores and comments can outlive every other row of their trace, so a project delete must
	// still find a trace that has only those left.
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{{ID: "sc", ProjectID: "p1", TraceID: "score-only", Name: "accuracy", Value: new(1.0), Source: "human"}}))
	require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{ID: "cm", ProjectID: "p1", TraceID: "comment-only", Text: "note", Source: "human"}))
	keys, err = store.ListProjectTraceKeys(ctx, "p1", 10)
	require.NoError(t, err)
	got = got[:0]
	for _, key := range keys {
		got = append(got, key.TraceID)
	}
	assert.ElementsMatch(t, []string{"fresh", "parts-only", "score-only", "comment-only"}, got)

	// Links are deleted after spans, so a delete that failed between the two leaves a trace with
	// only its links: a retry must still find it.
	require.NoError(t, store.CreateTraceSpanLinks(ctx, []*TraceSpanLink{{ProjectID: "p1", TraceID: "links-only", SpanID: "s", LogKind: TraceLinkedLogKindLLM, LogID: "l1", Method: "header"}}))
	keys, err = store.ListProjectTraceKeys(ctx, "p1", 10)
	require.NoError(t, err)
	got = got[:0]
	for _, key := range keys {
		got = append(got, key.TraceID)
	}
	assert.Contains(t, got, "links-only")
}

// A bounded histogram is capped from its aligned range before anything is read: the first bucket
// starts at the boundary at or before the lower bound and the last holds the upper bound.
func TestTraceHistogramCapsABoundedRange(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	from, to := time.Unix(59, 0).UTC(), time.Unix(120000, 0).UTC()
	_, err := store.GetTraceHistogram(ctx, TraceFilters{StartTime: &from, EndTime: &to}, 60)
	assert.ErrorIs(t, err, ErrTooManyHistogramBuckets, "2001 aligned buckets")

	from, to = time.Unix(0, 0).UTC(), time.Unix(119999, 0).UTC()
	result, err := store.GetTraceHistogram(ctx, TraceFilters{StartTime: &from, EndTime: &to}, 60)
	require.NoError(t, err)
	assert.Len(t, result.Buckets, MaxTraceHistogramBuckets)

	// Bounds far enough apart to saturate a time.Duration are counted in seconds.
	from, to = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	_, err = store.GetTraceHistogram(ctx, TraceFilters{StartTime: &from, EndTime: &to}, 365*24*3600)
	assert.ErrorIs(t, err, ErrTooManyHistogramBuckets)
}

// The zero-filled buckets of a range that starts before 1970 begin at the bucket that holds the
// start, the same boundary traceHistogramBucketCount counts from.
func TestGenerateBucketTimestampsAlignsBeforeTheEpoch(t *testing.T) {
	start, end := time.Unix(-30, 0).UTC(), time.Unix(-10, 0).UTC()
	assert.Equal(t, []int64{-60}, generateBucketTimestamps(&start, &end, 60))
	assert.EqualValues(t, 1, traceHistogramBucketCount(start, end, 60))

	start, end = time.Unix(-90, 0).UTC(), time.Unix(70, 0).UTC()
	assert.Equal(t, []int64{-120, -60, 0, 60}, generateBucketTimestamps(&start, &end, 60))
}

// Rows before 1970 land in the bucket the zero-filled list starts from: SQLite floors the bucket
// like the other dialects, so a pre-epoch trace is counted, not dropped.
func TestTraceHistogramCountsPreEpochTraces(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.db.Create(&Trace{ProjectID: "p1", TraceID: "old", StartTime: time.Unix(-30, 0).UTC()}).Error)
	from, to := time.Unix(-30, 0).UTC(), time.Unix(-10, 0).UTC()
	result, err := store.GetTraceHistogram(ctx, TraceFilters{StartTime: &from, EndTime: &to}, 60)
	require.NoError(t, err)
	require.Len(t, result.Buckets, 1)
	assert.EqualValues(t, -60, result.Buckets[0].Timestamp.Unix())
	assert.EqualValues(t, 1, result.Buckets[0].Count)

	var bucket int64
	require.NoError(t, store.db.Raw("SELECT "+unixBucketExpr("sqlite", 60)+" FROM (SELECT '1969-12-31 23:59:30' AS timestamp)").Scan(&bucket).Error)
	assert.EqualValues(t, -60, bucket, "the log bucket expression floors too")
}

// A bucket size that aligns the range outside the years a JSON timestamp can encode is refused
// before any query, instead of returning a bucket the response cannot serialize.
func TestTraceHistogramRefusesUnencodableBucketTimestamps(t *testing.T) {
	store := newTraceTestStore(t)
	from, to := time.Date(1969, 12, 31, 23, 59, 30, 0, time.UTC), time.Date(1969, 12, 31, 23, 59, 50, 0, time.UTC)
	_, err := store.GetTraceHistogram(context.Background(), TraceFilters{StartTime: &from, EndTime: &to}, 100000000000)
	assert.ErrorIs(t, err, ErrHistogramRangeOutOfBounds)
	_, err = store.GetTraceHistogram(context.Background(), TraceFilters{StartTime: &from, EndTime: &to}, 3600)
	assert.NoError(t, err)
}

// A range with no start, or no bounds, is refused when a stored trace's bucket cannot be encoded,
// the same answer a bounded range gets, instead of a bucket the response encoder rejects.
func TestTraceHistogramRefusesUnencodableBucketsWithoutBounds(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.db.Create(&Trace{ProjectID: "p1", TraceID: "old", StartTime: time.Date(1969, 12, 31, 23, 59, 30, 0, time.UTC)}).Error)
	to := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, filters := range map[string]TraceFilters{"no bounds": {}, "end only": {EndTime: &to}} {
		_, err := store.GetTraceHistogram(ctx, filters, 100000000000)
		assert.ErrorIs(t, err, ErrHistogramRangeOutOfBounds, name)
	}
	result, err := store.GetTraceHistogram(ctx, TraceFilters{}, 3600)
	require.NoError(t, err)
	assert.Len(t, result.Buckets, 1)
}

// Search and tag filters fold case the same way for stored values and typed terms, non-ASCII
// letters included, on SQLite, whose LOWER only folds ASCII.
func TestTraceSearchFoldsUnicodeCase(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	root := &TraceSpan{ProjectID: "p1", TraceID: "t", SpanID: "root", Name: "Échec 100%", Source: TraceSourceOTel, StartTime: time.Now(), TagsParsed: []string{"Échec"}}
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{root}))
	_, err := store.RecomputeTraceRollup(ctx, "p1", "t")
	require.NoError(t, err)
	for _, filters := range []TraceFilters{
		{Search: "échec"}, {Search: "ÉCHEC"}, {Search: "Échec 100%"}, {Tags: []string{"échec"}}, {Tags: []string{"ÉCHEC"}},
	} {
		result, err := store.SearchTraces(ctx, filters, PaginationOptions{})
		require.NoError(t, err)
		assert.Len(t, result.Traces, 1, "%+v", filters)
	}
	for _, filters := range []TraceFilters{{Search: "échec 1000%"}, {Search: "_"}, {Search: "é*"}, {Tags: []string{"éch"}}} {
		result, err := store.SearchTraces(ctx, filters, PaginationOptions{})
		require.NoError(t, err)
		assert.Empty(t, result.Traces, "%+v", filters)
	}
}

// HasProjectTraceUploads sees a project's upload rows and nobody else's.
func TestHasProjectTraceUploads(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "u-has", ProjectID: "p1", Source: TraceSourceBraintrust}))
	has, err := store.HasProjectTraceUploads(ctx, "p1")
	require.NoError(t, err)
	assert.True(t, has)
	has, err = store.HasProjectTraceUploads(ctx, "p2")
	require.NoError(t, err)
	assert.False(t, has)
	require.NoError(t, store.DeleteProjectTraceUploads(ctx, "p1"))
	has, err = store.HasProjectTraceUploads(ctx, "p1")
	require.NoError(t, err)
	assert.False(t, has)
}

// A project's uploads are deleted by project, rows with inline bytes included.
func TestDeleteProjectTraceUploads(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	for _, project := range []string{"p1", "p2"} {
		require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "u-" + project, ProjectID: project, Source: TraceSourceBraintrust}))
		require.NoError(t, store.SaveTraceUploadBytes(ctx, "u-"+project, []byte("file")))
	}
	require.NoError(t, store.DeleteProjectTraceUploads(ctx, "p1"))
	_, err := store.FindTraceUpload(ctx, "u-p1")
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = store.FindTraceUpload(ctx, "u-p2")
	assert.NoError(t, err)
}

// The filter bar's values are capped after they are ordered, so the same data gives the same menu.
func TestTraceFilterDataCapKeepsTheFirstValuesInOrder(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	base := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	spans := make([]TraceSpan, 201)
	for i := range spans {
		spans[i] = TraceSpan{ProjectID: "p1", TraceID: "t1", SpanID: fmt.Sprintf("s%03d", 200-i), Model: fmt.Sprintf("m%03d", 200-i), StartTime: base}
	}
	require.NoError(t, store.db.CreateInBatches(&spans, 100).Error)
	data, err := store.GetTraceFilterData(ctx, []string{"p1"})
	require.NoError(t, err)
	require.Len(t, data.Models, 200)
	assert.Equal(t, "m000", data.Models[0])
	assert.Equal(t, "m199", data.Models[199], "the value left out is the last in order")
}

// A start-time bound is an instant: a trace is in or out of the range by when it started, whatever
// offset the bound is written in or the start time was given in.
func TestTraceStartTimeBoundsCompareInstants(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	plusTwo := time.FixedZone("plus2", 2*3600)
	zone := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	require.NoError(t, store.db.Create(&Trace{ProjectID: "p1", TraceID: "utc", StartTime: zone}).Error)
	require.NoError(t, store.db.Create(&Trace{ProjectID: "p1", TraceID: "offset", StartTime: time.Date(2026, 11, 12, 13, 0, 0, 0, plusTwo)}).Error) // 11:00Z
	require.NoError(t, store.db.Create(&TraceSpan{ProjectID: "p1", TraceID: "utc", SpanID: "s1", StartTime: zone}).Error)
	require.NoError(t, store.db.Create(&TraceSpan{ProjectID: "p1", TraceID: "offset", SpanID: "s2", StartTime: time.Date(2026, 11, 12, 13, 0, 0, 0, plusTwo)}).Error)

	ids := func(result *TraceSearchResult) []string {
		var out []string
		for _, trace := range result.Traces {
			out = append(out, trace.TraceID)
		}
		return out
	}
	// 11:00+02:00 is 09:00Z, before both; 12:30+02:00 is 10:30Z, between them.
	from := time.Date(2026, 11, 12, 11, 0, 0, 0, plusTwo)
	result, err := store.SearchTraces(ctx, TraceFilters{StartTime: &from}, PaginationOptions{SortBy: "timestamp", Order: "asc"})
	require.NoError(t, err)
	assert.Equal(t, []string{"utc", "offset"}, ids(result))
	between := time.Date(2026, 11, 12, 12, 30, 0, 0, plusTwo)
	result, err = store.SearchTraces(ctx, TraceFilters{StartTime: &between}, PaginationOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"offset"}, ids(result))
	result, err = store.SearchTraces(ctx, TraceFilters{EndTime: &between}, PaginationOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"utc"}, ids(result))

	spans, err := store.SearchTraceSpans(ctx, TraceFilters{StartTime: &between}, PaginationOptions{})
	require.NoError(t, err)
	require.Len(t, spans.Spans, 1)
	assert.Equal(t, "offset", spans.Spans[0].TraceID)
}

// A histogram with no time range is capped at MaxTraceHistogramBuckets buckets: the handler's range
// check needs both bounds, so a one-second bucket over unbounded data must fail here instead.
func TestTraceHistogramWithoutBoundsIsCapped(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	base := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	traces := make([]Trace, MaxTraceHistogramBuckets+1)
	for i := range traces {
		traces[i] = Trace{ProjectID: "p1", TraceID: fmt.Sprintf("t%05d", i), StartTime: base.Add(time.Duration(i) * time.Second)}
	}
	require.NoError(t, store.db.CreateInBatches(&traces, 500).Error)
	_, err := store.GetTraceHistogram(ctx, TraceFilters{}, 1)
	assert.ErrorIs(t, err, ErrTooManyHistogramBuckets)

	result, err := store.GetTraceHistogram(ctx, TraceFilters{}, 2)
	require.NoError(t, err)
	assert.Len(t, result.Buckets, (MaxTraceHistogramBuckets+2)/2, "a bucket size that fits is unchanged")
}

// A pending upload that is issued again gets a fresh window and token, so the new upload URL works.
// A finished upload is never reopened.
func TestCreateTraceUploadRefreshesAPendingUpload(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	old := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "bt-key", ProjectID: "p1", Source: TraceSourceBraintrust, Token: "first", CreatedAt: old}))
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "bt-key", ProjectID: "p1", Source: TraceSourceBraintrust, Token: "second"}))
	upload, err := store.FindTraceUpload(ctx, "bt-key")
	require.NoError(t, err)
	assert.Equal(t, "second", upload.Token)
	assert.True(t, upload.CreatedAt.After(old), "the upload window starts again")

	// Issued again while its window is open, the upload keeps its token, so the URL handed out
	// first still works, and the caller is given that token.
	open := &TraceUpload{ID: "bt-key", ProjectID: "p1", Source: TraceSourceBraintrust, Token: "too-soon"}
	require.NoError(t, store.CreateTraceUpload(ctx, open))
	assert.Equal(t, "second", open.Token)
	upload, err = store.FindTraceUpload(ctx, "bt-key")
	require.NoError(t, err)
	assert.Equal(t, "second", upload.Token)

	require.NoError(t, store.SaveTraceUploadBytes(ctx, "bt-key", []byte("png")))
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "bt-key", ProjectID: "p1", Source: TraceSourceBraintrust, Token: "third"}))
	done, err := store.FindTraceUpload(ctx, "bt-key")
	require.NoError(t, err)
	assert.Equal(t, TraceUploadStatusDone, done.Status, "a finished upload stays finished")
	assert.Equal(t, "second", done.Token)

	// The caller learns what holds: the finished upload's status and token, not the ones it asked for.
	reissued := &TraceUpload{ID: "bt-key", ProjectID: "p1", Source: TraceSourceBraintrust, Token: "fourth"}
	require.NoError(t, store.CreateTraceUpload(ctx, reissued))
	assert.Equal(t, TraceUploadStatusDone, reissued.Status)
	assert.Equal(t, "second", reissued.Token)

	// Another project's expired pending upload with the same id is not refreshed: only the project
	// check can keep it, since the age check alone would let the refresh through.
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "bt-pending", ProjectID: "p1", Source: TraceSourceBraintrust, Token: "mine", CreatedAt: old}))
	other := &TraceUpload{ID: "bt-pending", ProjectID: "p2", Source: TraceSourceBraintrust, Token: "theirs"}
	require.NoError(t, store.CreateTraceUpload(ctx, other))
	assert.Equal(t, "p1", other.ProjectID, "the caller sees whose upload it is")
	pending, err := store.FindTraceUpload(ctx, "bt-pending")
	require.NoError(t, err)
	assert.Equal(t, "mine", pending.Token)
	assert.Equal(t, old, pending.CreatedAt.UTC().Truncate(time.Second), "the other project's upload window is untouched")
}

// TestFindTraceSpansByRowIDsAcceptsMoreIDsThanABackendBindsAtOnce pins that a lookup of more row ids
// than a statement can bind (SQLite stops at 32766) is split, and still finds the spans.
func TestFindTraceSpansByRowIDsAcceptsMoreIDsThanABackendBindsAtOnce(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t1", SpanID: "s1", RowID: "row-0"},
		{ProjectID: "p1", TraceID: "t1", SpanID: "s2", RowID: "row-39999"},
	}))
	ids := make([]string, 40000)
	for i := range ids {
		ids[i] = fmt.Sprintf("row-%d", i)
	}
	found, err := store.FindTraceSpansByRowIDs(ctx, "p1", ids)
	require.NoError(t, err)
	assert.Len(t, found, 2)
}

// TestFindTraceSpansReadsKeysOfManyTracesInFewQueries pins that the named spans of many traces are
// read in one statement per chunk of keys, match by trace and span together, and stay inside the project.
func TestFindTraceSpansReadsKeysOfManyTracesInFewQueries(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	const traces = 1200
	spans := make([]*TraceSpan, 0, traces+2)
	keys := make([]TraceSpanKey, 0, traces)
	for i := range traces {
		traceID := fmt.Sprintf("t%d", i)
		spans = append(spans, &TraceSpan{ProjectID: "p1", TraceID: traceID, SpanID: "root"}, &TraceSpan{ProjectID: "p1", TraceID: traceID, SpanID: "child"})
		// Even traces name their root and odd ones their child, so separate trace and span filters
		// would also return the span each trace was not asked for.
		wanted := "root"
		if i%2 == 1 {
			wanted = "child"
		}
		keys = append(keys, TraceSpanKey{TraceID: traceID, SpanID: wanted})
	}
	spans = append(spans, &TraceSpan{ProjectID: "p2", TraceID: "t0", SpanID: "root"})
	require.NoError(t, store.UpsertTraceSpans(ctx, spans))

	var queries atomic.Int32
	require.NoError(t, store.db.Callback().Query().Before("gorm:query").Register("count-find-trace-spans", func(*gorm.DB) { queries.Add(1) }))
	found, err := store.FindTraceSpans(ctx, "p1", keys)
	require.NoError(t, err)
	assert.Len(t, found, traces, "only the named span of each trace, only in the project")
	want := make(map[TraceSpanKey]bool, len(keys))
	for _, key := range keys {
		want[key] = true
	}
	got := make(map[TraceSpanKey]bool, len(found))
	for _, span := range found {
		assert.Equal(t, "p1", span.ProjectID)
		got[TraceSpanKey{TraceID: span.TraceID, SpanID: span.SpanID}] = true
	}
	assert.Equal(t, want, got, "exactly the named pair of each trace")
	assert.LessOrEqual(t, int(queries.Load()), 3, "1200 keys are read in chunks of 500")
}

// TestFindTraceSpansReturnsASpanOnceWhenItsKeyIsRepeatedAcrossChunks pins that a key named twice,
// once in each chunk of keys, returns its row once.
func TestFindTraceSpansReturnsASpanOnceWhenItsKeyIsRepeatedAcrossChunks(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{{ProjectID: "p1", TraceID: "t", SpanID: "s"}}))
	keys := make([]TraceSpanKey, 0, traceSpanKeyChunk+1)
	keys = append(keys, TraceSpanKey{TraceID: "t", SpanID: "s"})
	for i := 1; i < traceSpanKeyChunk; i++ {
		keys = append(keys, TraceSpanKey{TraceID: "t", SpanID: fmt.Sprintf("absent-%d", i)})
	}
	keys = append(keys, TraceSpanKey{TraceID: "t", SpanID: "s"})
	found, err := store.FindTraceSpans(ctx, "p1", keys)
	require.NoError(t, err)
	assert.Len(t, found, 1, "the span is returned once however often its key is named")
}

// TestDeleteTracesHandlesTheAcceptedBatchSize pins that a request naming a thousand traces is
// deleted in a few statements per table, not one per trace and table, that every row of those
// traces goes, and that another project's trace with the same id stays.
func TestDeleteTracesHandlesTheAcceptedBatchSize(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	const traces = 1000
	var spans []*TraceSpan
	var scores []*TraceScore
	keys := make([]TraceKey, 0, traces)
	for i := range traces {
		traceID := fmt.Sprintf("t%d", i)
		spans = append(spans, &TraceSpan{ProjectID: "p1", TraceID: traceID, SpanID: "root"})
		scores = append(scores, &TraceScore{ID: "sc-" + traceID, ProjectID: "p1", TraceID: traceID, Name: "q", DataType: "numeric", Value: new(1.0)})
		keys = append(keys, TraceKey{ProjectID: "p1", TraceID: traceID})
	}
	spans = append(spans, &TraceSpan{ProjectID: "p2", TraceID: "t0", SpanID: "root"})
	require.NoError(t, store.UpsertTraceSpans(ctx, spans))
	require.NoError(t, store.UpsertTraceScores(ctx, scores))

	var statements atomic.Int32
	require.NoError(t, store.db.Callback().Raw().Before("gorm:raw").Register("count-delete-traces", func(*gorm.DB) { statements.Add(1) }))
	require.NoError(t, store.DeleteTraces(ctx, keys))
	assert.LessOrEqual(t, int(statements.Load()), len(traceChildTables)*2, "two chunks of 500, one statement per table each")

	for _, traceID := range []string{"t0", "t499", "t500", "t999"} {
		remaining, err := store.ListTraceSpans(ctx, "p1", traceID)
		require.NoError(t, err)
		assert.Empty(t, remaining, traceID)
		kept, err := store.ListTraceScores(ctx, "p1", traceID)
		require.NoError(t, err)
		assert.Empty(t, kept, traceID)
	}
	other, err := store.ListTraceSpans(ctx, "p2", "t0")
	require.NoError(t, err)
	assert.Len(t, other, 1, "the same trace id in another project is untouched")
}

// TestCompletedUploadRowKeepsTheStoredToken pins that a completion which read its row before the
// upload URL was issued again lays only its outcome over the stored row, so it cannot bring back
// the old token or window.
func TestCompletedUploadRowKeepsTheStoredToken(t *testing.T) {
	stored := &TraceUpload{ID: "u1", ProjectID: "p1", Token: "fresh", Status: TraceUploadStatusPending, CreatedAt: time.Now().UTC()}
	retained := &TraceUpload{ID: "u1", ProjectID: "p1", Token: "stale", Status: TraceUploadStatusDone, ObjectKey: "k", SizeBytes: 7, CreatedAt: time.Now().UTC().Add(-time.Minute)}
	row := completedUploadRow(stored, retained)
	assert.Equal(t, "fresh", row.Token)
	assert.Equal(t, stored.CreatedAt, row.CreatedAt)
	assert.Equal(t, TraceUploadStatusDone, row.Status)
	assert.Equal(t, "k", row.ObjectKey)
	assert.EqualValues(t, 7, row.SizeBytes)
}

// Two issues of one stale pending upload renew it once: the later issue finds a fresh window and
// is handed the token the first stored, so the URL the first caller returned keeps working.
func TestCreateTraceUploadRenewsAStaleUploadOnce(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	stale := time.Now().UTC().Add(-2 * TraceUploadWindow).Truncate(time.Second)
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "lf-p1-media", ProjectID: "p1", Source: TraceSourceLangfuse, Token: "expired", CreatedAt: stale}))

	first := &TraceUpload{ID: "lf-p1-media", ProjectID: "p1", Source: TraceSourceLangfuse, Token: "first"}
	second := &TraceUpload{ID: "lf-p1-media", ProjectID: "p1", Source: TraceSourceLangfuse, Token: "second"}
	require.NoError(t, store.CreateTraceUpload(ctx, first))
	require.NoError(t, store.CreateTraceUpload(ctx, second))
	assert.Equal(t, "first", first.Token)
	assert.Equal(t, "first", second.Token, "the later issue gets the token that holds")
	stored, err := store.FindTraceUpload(ctx, "lf-p1-media")
	require.NoError(t, err)
	assert.Equal(t, "first", stored.Token)
	assert.True(t, stored.CreatedAt.After(stale), "the window was renewed")
}

// TestTraceExperimentsAreRegisteredOnce pins experiments: registering one again keeps the first
// row, and experiments are listed newest first for the projects asked for.
func TestTraceExperimentsAreRegisteredOnce(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	first := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	require.NoError(t, store.RegisterTraceExperiment(ctx, &TraceExperiment{ProjectID: "p1", ID: "exp-1", Name: "baseline", Source: TraceSourceBraintrust, CreatedAt: first}))
	require.NoError(t, store.RegisterTraceExperiment(ctx, &TraceExperiment{ProjectID: "p1", ID: "exp-1", Name: "renamed", Source: TraceSourceBraintrust}))
	require.NoError(t, store.RegisterTraceExperiment(ctx, &TraceExperiment{ProjectID: "p1", ID: "exp-2", Name: "candidate", Source: TraceSourceLangfuse, DatasetName: "golden"}))
	require.NoError(t, store.RegisterTraceExperiment(ctx, &TraceExperiment{ProjectID: "p2", ID: "exp-1", Name: "other project", Source: TraceSourceBraintrust}))

	found, err := store.FindTraceExperiment(ctx, "p1", "exp-1")
	require.NoError(t, err)
	assert.Equal(t, "baseline", found.Name, "a repeat registration keeps the stored row")
	assert.Equal(t, first, found.CreatedAt.UTC())
	_, err = store.FindTraceExperiment(ctx, "p1", "absent")
	assert.ErrorIs(t, err, ErrNotFound)
	listed, err := store.ListTraceExperiments(ctx, []string{"p1"}, 10, 0)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	assert.Equal(t, "candidate", listed[0].Name, "newest first")
	everywhere, err := store.ListTraceExperiments(ctx, nil, 10, 0)
	require.NoError(t, err)
	assert.Len(t, everywhere, 3)

	// A deleted project's experiments go with it; another project's stay.
	require.NoError(t, store.DeleteTraceExperiments(ctx, "p1"))
	listed, err = store.ListTraceExperiments(ctx, []string{"p1"}, 10, 0)
	require.NoError(t, err)
	assert.Empty(t, listed)
	everywhere, err = store.ListTraceExperiments(ctx, nil, 10, 0)
	require.NoError(t, err)
	assert.Len(t, everywhere, 1)
}

// seedBenchTrace stores one trace of n spans whose payloads are sized like real model calls: a few
// kilobytes of messages, plus metadata and attributes. The first span is the root.
func seedBenchTrace(b testing.TB, store *RDBLogStore, traceID string, n int) {
	b.Helper()
	seedTraceWithPayload(b, store, traceID, n, `[{"role":"user","content":"`+strings.Repeat("context ", 500)+`"}]`)
}

// seedTraceWithPayload stores one trace of n spans that each carry payload as input and output.
func seedTraceWithPayload(b testing.TB, store *RDBLogStore, traceID string, n int, payload string) {
	b.Helper()
	start := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	spans := make([]*TraceSpan, n)
	for i := range spans {
		spans[i] = &TraceSpan{
			ProjectID: "p1", TraceID: traceID, SpanID: "s" + strconv.Itoa(i), Source: TraceSourceOTel, Name: "chat", Kind: TraceSpanKindLLM,
			StartTime: start.Add(time.Duration(i) * time.Millisecond), EndTime: new(start.Add(time.Second)),
			Input: payload, Output: payload, Model: "gpt-4o", PromptTokens: 1000, CompletionTokens: 200, TotalTokens: 1200, Cost: new(0.01),
			MetadataParsed:   map[string]any{"tenant": "acme", "release": "v1.4.0"},
			TagsParsed:       []string{"rag", "sample"},
			AttributesParsed: map[string]any{"llm.provider": "openai", "otel.scope.name": "bench", "resource": map[string]any{"service.name": "bench", "telemetry.sdk.language": "python"}},
		}
		if i > 0 {
			spans[i].ParentSpanIDsParsed = []string{"s0"}
		}
	}
	require.NoError(b, store.UpsertTraceSpans(context.Background(), spans))
}

// BenchmarkRecomputeTraceRollup measures rebuilding one trace's rollup row, which runs every time a
// part of the trace arrives. Its cost must not grow with the size of the span payloads.
func BenchmarkRecomputeTraceRollup(b *testing.B) {
	store := newTraceTestStore(b)
	seedBenchTrace(b, store, "t1", 50)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := store.RecomputeTraceRollup(ctx, "p1", "t1"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTraceReads measures the dashboard's reads: one trace's spans for the trace sheet, and a
// page of the traces list.
func BenchmarkTraceReads(b *testing.B) {
	store := newTraceTestStore(b)
	ctx := context.Background()
	for i := range 60 {
		traceID := "t" + strconv.Itoa(i)
		seedBenchTrace(b, store, traceID, 5)
		_, err := store.RecomputeTraceRollup(ctx, "p1", traceID)
		require.NoError(b, err)
	}
	seedBenchTrace(b, store, "big", 50)
	b.Run("ListTraceSpans_50", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := store.ListTraceSpans(ctx, "p1", "big"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SearchTraces_page_50", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := store.SearchTraces(ctx, TraceFilters{ProjectIDs: []string{"p1"}}, PaginationOptions{Limit: 50}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SearchTraceSpans_page_50", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := store.SearchTraceSpans(ctx, TraceFilters{ProjectIDs: []string{"p1"}}, PaginationOptions{Limit: 50}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// TestRollupReadsSpanSummariesNotPayloads pins what the rollup and the gateway matcher load: every
// column they compute from, and none of the payload columns. A trace is rolled up each time a part
// of it arrives, so loading every span's input and output there costs memory in step with payload
// size. The rollup still shows the root span's input, output and tags.
func TestRollupReadsSpanSummariesNotPayloads(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	seedBenchTrace(t, store, "t1", 3)

	summaries, err := store.ListTraceSpanSummaries(ctx, "p1", "t1", false)
	require.NoError(t, err)
	require.Len(t, summaries, 3)
	for _, span := range summaries {
		assert.Empty(t, span.Input)
		assert.Empty(t, span.Output)
		assert.Nil(t, span.MetadataParsed)
		assert.Nil(t, span.AttributesParsed)
		assert.Equal(t, 1200, span.TotalTokens)
		assert.Equal(t, []string{"rag", "sample"}, span.TagsParsed)
		require.NotNil(t, span.DurationMs)
	}
	assert.Equal(t, "s0", summaries[1].ParentSpanID)

	withInput, err := store.ListTraceSpanSummaries(ctx, "p1", "t1", true)
	require.NoError(t, err)
	assert.NotEmpty(t, withInput[0].Input, "the matcher fingerprints the input")
	assert.Empty(t, withInput[0].Output)

	full, err := store.ListTraceSpans(ctx, "p1", "t1")
	require.NoError(t, err)
	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Equal(t, full[0].Input, trace.Input)
	assert.Equal(t, full[0].Output, trace.Output)
	assert.Equal(t, []string{"rag", "sample"}, trace.TagsParsed)
	assert.Equal(t, 3600, trace.TotalTokens)
	first := trace.CreatedAt

	// A second rollup keeps the first-seen time and still reads the root's payload.
	again, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.True(t, first.Equal(again.CreatedAt))
	assert.Equal(t, full[0].Input, again.Input)
}

// TestRollupTakesTheRootsNameAndPayloadFromOneRead pins that the trace row shows one revision of its
// root: when ingest replaces the root between the summary read and the payload read, the name, end
// and partial flag come from the same row as the input and output.
func TestRollupTakesTheRootsNameAndPayloadFromOneRead(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	seedTraceWithPayload(t, store, "t1", 2, "old")

	replaced := false
	name := "test:replace-root-after-summaries"
	require.NoError(t, store.db.Callback().Query().After("gorm:query").Register(name, func(db *gorm.DB) {
		if replaced || db.Statement.Table != "trace_spans" || len(db.Statement.Omits) == 0 {
			return
		}
		replaced = true
		ended := time.Date(2026, 11, 12, 10, 0, 5, 0, time.UTC)
		require.NoError(t, store.db.Session(&gorm.Session{NewDB: true}).Model(&TraceSpan{}).
			Where("project_id = ? AND trace_id = ? AND span_id = ?", "p1", "t1", "s0").
			Updates(map[string]any{"name": "renamed", "end_time": ended, "input": "new in", "output": "new out"}).Error)
	}))
	t.Cleanup(func() { _ = store.db.Callback().Query().Remove(name) })

	trace, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
	require.NoError(t, err)
	require.True(t, replaced)
	assert.Equal(t, "new in", trace.Input)
	assert.Equal(t, "new out", trace.Output)
	assert.Equal(t, "renamed", trace.Name, "the name comes from the root row the payload was read from")
	require.NotNil(t, trace.EndTime)
	assert.True(t, time.Date(2026, 11, 12, 10, 0, 5, 0, time.UTC).Equal(*trace.EndTime))
}

// TestTraceSpanPartContentIDIsStable pins the id of a stored part. It is the dedupe key of every part
// already in a store, so an optimization of the hash must produce the same bytes.
func TestTraceSpanPartContentIDIsStable(t *testing.T) {
	part := &TraceSpanPart{ProjectID: "p1", TraceID: "t1", SpanID: "s1", RowID: "row-1", IsMerge: true, Payload: `{"span_id":"s1","trace_id":"t1"}`}
	assert.Equal(t, "d8e58ab16667d9f61eede6d6e97527399bd501aad522e436545f0ec5e862f0a2", part.ContentID())
	assert.LessOrEqual(t, testing.AllocsPerRun(100, func() { _ = part.ContentID() }), 3.0)
}

// TestTraceSpanPartHeadersCarryNoPayload pins the two-step part read of the ingest path: headers
// first, in receive order and without payloads, then the payloads of only the parts it asks for.
func TestTraceSpanPartHeadersCarryNoPayload(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	at := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	parts := []*TraceSpanPart{
		{ProjectID: "p1", TraceID: "t1", SpanID: "s1", Source: TraceSourceOTel, ReceivedAt: at, Payload: `{"name":"base"}`},
		{ProjectID: "p1", TraceID: "t1", SpanID: "s1", Source: TraceSourceOTel, ReceivedAt: at.Add(time.Second), IsMerge: true, Payload: `{"name":"merge"}`},
		{ProjectID: "p1", TraceID: "t1", SpanID: "s2", Source: TraceSourceOTel, ReceivedAt: at, Payload: `{"name":"other"}`},
	}
	_, err := store.BatchCreateTraceSpanParts(ctx, parts)
	require.NoError(t, err)

	headers, err := store.ListTraceSpanPartHeadersForSpans(ctx, "p1", "t1", []string{"s1"})
	require.NoError(t, err)
	require.Len(t, headers, 2)
	assert.Equal(t, []string{parts[0].ID, parts[1].ID}, []string{headers[0].ID, headers[1].ID}, "receive order")
	assert.Empty(t, headers[0].Payload)
	assert.True(t, headers[1].IsMerge)
	assert.True(t, at.Equal(headers[0].ReceivedAt))

	loaded, err := store.FindTraceSpanParts(ctx, []string{parts[1].ID, "missing"})
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	assert.Equal(t, `{"name":"merge"}`, loaded[0].Payload)
	none, err := store.FindTraceSpanParts(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, none)
}

// allocatedBytes is the heap a run of fn allocates, averaged over a few runs.
func allocatedBytes(fn func()) uint64 {
	const runs = 5
	fn() // warm caches and pools
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / runs
}

// TestRecomputeTraceRollup_AllocationScaling pins that rolling a trace up costs memory in step with
// its span count, not with the size of what the spans carry. The rollup runs each time a part of a
// trace arrives, so a trace of large model calls must not be re-read in full every time. Only the
// root's input and output, which the trace row shows, are loaded.
func TestRecomputeTraceRollup_AllocationScaling(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	const spans = 40
	small, large := strings.Repeat("x", 200), strings.Repeat("x", 200_000)
	seedTraceWithPayload(t, store, "small", spans, small)
	seedTraceWithPayload(t, store, "large", spans, large)
	measure := func(traceID string) uint64 {
		return allocatedBytes(func() {
			_, err := store.RecomputeTraceRollup(ctx, "p1", traceID)
			require.NoError(t, err)
		})
	}
	smallBytes, largeBytes := measure("small"), measure("large")
	// The large trace holds 1000x the payload: 16MB in all. Loading only the root's two payloads,
	// with the copies a driver and an upsert make, stays under a quarter of that. A full load takes twice it.
	extra := int64(largeBytes) - int64(smallBytes)
	assert.Less(t, extra, int64(spans*2*len(large)/4), "rollup of large payloads allocated %d bytes, of small ones %d", largeBytes, smallBytes)
}

// FindTraceSpanParts reads any number of ids: a batch can touch spans with tens of thousands of
// earlier parts, more than a database takes as parameters in one statement.
func TestFindTraceSpanPartsReadsMoreIDsThanOneStatementHolds(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	_, err := store.BatchCreateTraceSpanParts(ctx, []*TraceSpanPart{
		{ID: "keep-1", ProjectID: "p1", TraceID: "t", SpanID: "s", Source: TraceSourceOTel, Payload: "{}", ReceivedAt: time.Now()},
		{ID: "keep-2", ProjectID: "p1", TraceID: "t", SpanID: "s", Source: TraceSourceOTel, Payload: "{}", ReceivedAt: time.Now()},
	})
	require.NoError(t, err)
	ids := make([]string, 0, 40002)
	for i := range 40000 {
		ids = append(ids, fmt.Sprintf("absent-%d", i))
	}
	ids = append(ids, "keep-1", "keep-2")
	parts, err := store.FindTraceSpanParts(ctx, ids)
	require.NoError(t, err)
	assert.Len(t, parts, 2)
}

const evalQALogStoreDB = "evalsqa_logstore"

// trySetupEvalQAPostgresLogDB opens a fresh schema in the dedicated evalsqa_logstore Postgres database.
func trySetupEvalQAPostgresLogDB(t *testing.T, schema string) *gorm.DB {
	t.Helper()
	admin, err := gorm.Open(postgres.Open(postgresDSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil
	}
	adminSQL, err := admin.DB()
	if err != nil || adminSQL.Ping() != nil {
		return nil
	}
	defer adminSQL.Close()

	var exists bool
	require.NoError(t, admin.Raw("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = ?)", evalQALogStoreDB).Scan(&exists).Error)
	if !exists {
		if err := admin.Exec("CREATE DATABASE " + evalQALogStoreDB).Error; err != nil {
			require.NoError(t, admin.Raw("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = ?)", evalQALogStoreDB).Scan(&exists).Error)
			require.True(t, exists, "create %s: %v", evalQALogStoreDB, err)
		}
	}

	dsn := strings.Replace(postgresDSN, "dbname=bifrost ", "dbname="+evalQALogStoreDB+" ", 1)
	dsn = strings.Replace(dsn, "search_path="+pgTestSchema, "search_path="+schema, 1)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB.Ping() != nil {
		return nil
	}
	t.Cleanup(func() {
		_ = db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE").Error
		_ = sqlDB.Close()
	})
	require.NoError(t, db.Exec("DROP SCHEMA IF EXISTS "+schema+" CASCADE").Error)
	require.NoError(t, db.Exec("CREATE SCHEMA "+schema).Error)
	return db
}

type traceQABackend struct {
	name  string
	setup func(t *testing.T) *RDBLogStore
}

func traceQABackends(schema string) []traceQABackend {
	return []traceQABackend{
		{
			name:  "sqlite",
			setup: func(t *testing.T) *RDBLogStore { return newTraceTestStore(t) },
		},
		{
			name: "postgres",
			setup: func(t *testing.T) *RDBLogStore {
				t.Helper()
				db := trySetupEvalQAPostgresLogDB(t, schema)
				if db == nil {
					t.Skip("Postgres not available")
				}
				require.NoError(t, db.AutoMigrate(append(traceModels(), &TraceExperiment{})...))
				return &RDBLogStore{db: db, logger: testLogger{}}
			},
		},
		{
			name: "clickhouse",
			setup: func(t *testing.T) *RDBLogStore {
				t.Helper()
				ch := trySetupClickHouseStore(t)
				for _, table := range []string{
					"trace_span_parts", "trace_spans", "trace_span_links", "traces",
					"trace_scores", "trace_comments", "trace_uploads", "trace_dirty_marks", "trace_experiments",
				} {
					require.NoError(t, ch.db.Exec("TRUNCATE TABLE "+table).Error)
				}
				return ch.RDBLogStore
			},
		},
	}
}

// scoreIDs returns the ids of scores, in their order.
func scoreIDs(scores []*TraceScore) []string {
	ids := make([]string, len(scores))
	for i, score := range scores {
		ids[i] = score.ID
	}
	return ids
}

// TestUpsertTraceScoresKeepsTheFirstCreationDateBackends pins that rewriting a score under its id
// updates its value and keeps the date it was first written, whichever database holds it, and that
// a score written for the first time with no date gets one.
func TestUpsertTraceScoresKeepsTheFirstCreationDateBackends(t *testing.T) {
	for _, backend := range traceQABackends("evalsqa_trace_score_first_date") {
		t.Run(backend.name, func(t *testing.T) {
			ctx := context.Background()
			store := backend.setup(t)
			first := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
			require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
				{ID: "s1", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(1.0), Source: TraceAuthorSDK, CreatedAt: first},
			}))
			require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
				{ID: "s1", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(0.25), Source: TraceAuthorSDK, CreatedAt: first.Add(5 * time.Minute)},
				{ID: "s2", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(0.5), Source: TraceAuthorSDK},
			}))
			scores, err := store.ListTraceScores(ctx, "p1", "t1")
			require.NoError(t, err)
			byID := map[string]*TraceScore{}
			for _, score := range scores {
				byID[score.ID] = score
			}
			require.Len(t, byID, 2)
			assert.True(t, first.Equal(byID["s1"].CreatedAt), "the rewritten score keeps its first date, got %s", byID["s1"].CreatedAt)
			assert.InDelta(t, 0.25, *byID["s1"].Value, 1e-9, "the value is the rewritten one")
			assert.WithinDuration(t, time.Now(), byID["s2"].CreatedAt, time.Minute, "a new score with no date gets one")
		})
	}
}

// TestUpsertTraceScoresMultiBatchAndMultiProjectBackends checks UpsertTraceScores when
// a single call spans >200 scores (multiple CreateInBatches chunks) or multiple projects.
func TestUpsertTraceScoresMultiBatchAndMultiProjectBackends(t *testing.T) {
	for _, backend := range traceQABackends("evalsqa_trace_score_batch") {
		t.Run(backend.name, func(t *testing.T) {
			ctx := context.Background()
			store := backend.setup(t)
			now := time.Now().UTC().Truncate(time.Millisecond)

			t.Run("multi_project_scores", func(t *testing.T) {
				require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
					{ID: "mp-1", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(1.0), Source: TraceAuthorSDK, CreatedAt: now},
					{ID: "mp-2", ProjectID: "p2", TraceID: "t1", Name: "acc", Value: new(0.5), Source: TraceAuthorSDK, CreatedAt: now},
				}), "multi-project UpsertTraceScores must succeed")
				p1, err := store.ListTraceScores(ctx, "p1", "t1")
				require.NoError(t, err)
				assert.Equal(t, []string{"mp-1"}, scoreIDs(p1), "project p1 holds its own score")
				p2, err := store.ListTraceScores(ctx, "p2", "t1")
				require.NoError(t, err)
				assert.Equal(t, []string{"mp-2"}, scoreIDs(p2), "project p2 holds its own score")
			})

			t.Run("multi_batch_scores_over_200", func(t *testing.T) {
				batch := make([]*TraceScore, 205)
				for i := range batch {
					batch[i] = &TraceScore{
						ID: fmt.Sprintf("b-%03d", i), ProjectID: "p1", TraceID: "t1",
						Name: "acc", Value: new(1.0), Source: TraceAuthorSDK, CreatedAt: now,
					}
				}
				require.NoError(t, store.UpsertTraceScores(ctx, batch), "multi-batch (>200) UpsertTraceScores must succeed")
				stored, err := store.ListTraceScores(ctx, "p1", "t1")
				require.NoError(t, err)
				ids := scoreIDs(stored)
				for i := range batch {
					assert.Contains(t, ids, fmt.Sprintf("b-%03d", i), "every chunk is stored")
				}
			})

			t.Run("multi_batch_parts_over_200", func(t *testing.T) {
				parts := make([]*TraceSpanPart, 205)
				for i := range parts {
					parts[i] = &TraceSpanPart{
						ProjectID: "p1", TraceID: "t-batch", SpanID: fmt.Sprintf("sp-%03d", i),
						Source: TraceSourceOTel, Payload: fmt.Sprintf(`{"i":%d}`, i), ReceivedAt: now,
					}
				}
				_, err := store.BatchCreateTraceSpanParts(ctx, parts)
				require.NoError(t, err, "multi-batch (>200) BatchCreateTraceSpanParts must succeed")
				for _, spanID := range []string{"sp-000", "sp-204"} {
					stored, err := store.ListTraceSpanParts(ctx, "p1", "t-batch", spanID)
					require.NoError(t, err)
					assert.Len(t, stored, 1, "the part of %s is stored", spanID)
				}
			})

			t.Run("multi_batch_spans_over_100", func(t *testing.T) {
				spans := make([]*TraceSpan, 105)
				for i := range spans {
					spans[i] = &TraceSpan{
						ProjectID: "p1", TraceID: "t-batch", SpanID: fmt.Sprintf("sp-%03d", i),
						Source: TraceSourceOTel, StartTime: now,
					}
				}
				require.NoError(t, store.UpsertTraceSpans(ctx, spans), "multi-batch (>100) UpsertTraceSpans must succeed")
				stored, err := store.ListTraceSpans(ctx, "p1", "t-batch")
				require.NoError(t, err)
				require.Len(t, stored, 105, "every chunk is stored")
				assert.Equal(t, "sp-104", stored[len(stored)-1].SpanID)
			})

			t.Run("multi_batch_dirty_marks_over_200", func(t *testing.T) {
				dirtyKeys := make([]TraceKey, 205)
				for i := range dirtyKeys {
					dirtyKeys[i] = TraceKey{ProjectID: "p1", TraceID: fmt.Sprintf("td-%03d", i)}
				}
				require.NoError(t, store.MarkTracesDirty(ctx, dirtyKeys), "multi-batch (>200) MarkTracesDirty must succeed")
				marks, err := store.ListDirtyTraces(ctx, 1000)
				require.NoError(t, err)
				queued := map[string]bool{}
				for _, mark := range marks {
					queued[mark.TraceID] = true
				}
				for _, key := range dirtyKeys {
					assert.True(t, queued[key.TraceID], "%s is queued", key.TraceID)
				}
			})

			t.Run("multi_batch_span_links_over_200", func(t *testing.T) {
				links := make([]*TraceSpanLink, 205)
				for i := range links {
					links[i] = &TraceSpanLink{
						ProjectID: "p1", TraceID: "t-batch", SpanID: "sp-001",
						LogKind: TraceLinkedLogKindLLM, LogID: fmt.Sprintf("log-%03d", i), Method: "header",
					}
				}
				require.NoError(t, store.CreateTraceSpanLinks(ctx, links), "multi-batch (>200) CreateTraceSpanLinks must succeed")
				stored, err := store.ListTraceSpanLinks(ctx, "p1", "t-batch")
				require.NoError(t, err)
				require.Len(t, stored, 205, "every chunk is stored")
				logIDs := make([]string, len(stored))
				for i, link := range stored {
					logIDs[i] = link.LogID
				}
				assert.Contains(t, logIDs, "log-204")
			})
		})
	}
}

// TestDeleteExpiredTraceRowsBatchPostgres checks the SQL retention delete paths on Postgres: a
// trace whose rollup was built while its span was live loses its span, link, score, comment, part,
// upload and rollup once they all expired.
func TestDeleteExpiredTraceRowsBatchPostgres(t *testing.T) {
	db := trySetupEvalQAPostgresLogDB(t, "evalsqa_trace_expired_pg")
	if db == nil {
		t.Skip("Postgres not available")
	}
	require.NoError(t, db.AutoMigrate(traceModels()...))
	store := &RDBLogStore{db: db, logger: testLogger{}}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	soon, sweep := now.Add(time.Hour), now.Add(2*time.Hour)

	require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
		{ProjectID: "p1", TraceID: "t-exp", SpanID: "s1", Source: TraceSourceOTel, StartTime: now, ExpiresAt: &soon},
	}))
	_, err := store.RecomputeTraceRollup(ctx, "p1", "t-exp")
	require.NoError(t, err)
	trace, err := store.FindTrace(ctx, "p1", "t-exp")
	require.NoError(t, err, "the rollup is built while the span is live")
	require.NotNil(t, trace.ExpiresAt)
	require.True(t, trace.ExpiresAt.Equal(soon), "the rollup expires with its span: %s, want %s", trace.ExpiresAt, soon)
	require.NoError(t, store.CreateTraceSpanLinks(ctx, []*TraceSpanLink{
		{ProjectID: "p1", TraceID: "t-exp", SpanID: "s1", LogKind: TraceLinkedLogKindLLM, LogID: "log-1", Method: "header", ExpiresAt: &soon},
	}))
	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
		{ID: "sc-exp", ProjectID: "p1", TraceID: "t-exp", Name: "acc", Value: new(1.0), Source: TraceAuthorSDK, ExpiresAt: &soon},
	}))
	require.NoError(t, store.CreateTraceComment(ctx, &TraceComment{
		ID: "cm-exp", ProjectID: "p1", TraceID: "t-exp", Text: "old", Source: TraceAuthorHuman, ExpiresAt: &soon,
	}))
	_, err = store.BatchCreateTraceSpanParts(ctx, []*TraceSpanPart{{ProjectID: "p1", TraceID: "t-exp", SpanID: "s1", Source: TraceSourceOTel, Payload: "{}", ExpiresAt: &soon}})
	require.NoError(t, err)
	require.NoError(t, store.CreateTraceUpload(ctx, &TraceUpload{ID: "up-exp", ProjectID: "p1", Source: TraceSourceOTel, ExpiresAt: &soon}))

	var total int64
	for range 10 {
		deleted, err := store.DeleteExpiredTraceRowsBatch(ctx, sweep, 100)
		require.NoError(t, err)
		if deleted == 0 {
			break
		}
		total += deleted
	}
	assert.Equal(t, int64(7), total, "one span, link, score, comment, part, upload and rollup")

	_, err = store.FindTrace(ctx, "p1", "t-exp")
	assert.ErrorIs(t, err, ErrNotFound, "the rollup goes once its spans are gone")
	spans, err := store.ListTraceSpans(ctx, "p1", "t-exp")
	require.NoError(t, err)
	assert.Empty(t, spans)
	parts, err := store.ListTraceSpanParts(ctx, "p1", "t-exp", "s1")
	require.NoError(t, err)
	assert.Empty(t, parts)
	links, err := store.ListTraceSpanLinks(ctx, "p1", "t-exp")
	require.NoError(t, err)
	assert.Empty(t, links)
	scores, err := store.ListTraceScores(ctx, "p1", "t-exp")
	require.NoError(t, err)
	assert.Empty(t, scores)
	comments, err := store.ListTraceComments(ctx, "p1", "t-exp")
	require.NoError(t, err)
	assert.Empty(t, comments)
	_, err = store.FindTraceUpload(ctx, "up-exp")
	assert.ErrorIs(t, err, ErrNotFound)
}

// TestLockTraceRowsBlocksConcurrentPostgresTransaction proves that lockTraceRows (SELECT ... FOR UPDATE
// in tracesScoresLeave) genuinely locks trace_scores rows on Postgres across two concurrent transactions.
func TestLockTraceRowsBlocksConcurrentPostgresTransaction(t *testing.T) {
	db := trySetupEvalQAPostgresLogDB(t, "evalsqa_trace_score_lock")
	if db == nil {
		t.Skip("Postgres not available")
	}
	require.NoError(t, db.AutoMigrate(traceModels()...))
	store := &RDBLogStore{db: db, logger: testLogger{}}
	ctx := context.Background()

	require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
		{ID: "sc-lock", ProjectID: "p1", TraceID: "t1", Name: "acc", Value: new(0.5), Source: TraceAuthorSDK},
	}))

	tx1 := db.Begin()
	require.NoError(t, tx1.Error)
	released := false
	defer func() {
		if !released {
			tx1.Rollback()
		}
	}()

	_, left, err := tracesScoresLeave(tx1, []*TraceScore{
		{ID: "sc-lock", ProjectID: "p1", TraceID: "t2", Name: "acc", Value: new(0.5), Source: TraceAuthorSDK},
	})
	require.NoError(t, err)
	require.Equal(t, []TraceKey{{ProjectID: "p1", TraceID: "t1"}}, left)

	// A second transaction attempting UpsertTraceScores on the same score must block until tx1 commits.
	done := make(chan error, 1)
	go func() {
		done <- store.UpsertTraceScores(ctx, []*TraceScore{
			{ID: "sc-lock", ProjectID: "p1", TraceID: "t3", Name: "acc", Value: new(0.9), Source: TraceAuthorSDK},
		})
	}()

	select {
	case err := <-done:
		t.Fatalf("concurrent UpsertTraceScores did not block while FOR UPDATE lock was held (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}

	require.NoError(t, tx1.Commit().Error)
	released = true

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatalf("concurrent UpsertTraceScores did not unblock after tx1 committed")
	}
}

// TestTraceHistogramPreEpochBackends checks GetTraceHistogram on pre-1970 timestamps
// across SQLite, Postgres, and ClickHouse.
func TestTraceHistogramPreEpochBackends(t *testing.T) {
	for _, backend := range traceQABackends("evalsqa_trace_hist_preepoch") {
		t.Run(backend.name, func(t *testing.T) {
			ctx := context.Background()
			store := backend.setup(t)
			preEpoch := time.Date(1969, 12, 31, 23, 30, 0, 0, time.UTC)
			require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
				{ProjectID: "p1", TraceID: "old", SpanID: "s1", Source: TraceSourceOTel, StartTime: preEpoch},
			}))
			_, err := store.RecomputeTraceRollup(ctx, "p1", "old")
			require.NoError(t, err)

			from := time.Date(1969, 12, 31, 23, 0, 0, 0, time.UTC)
			to := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
			hist, err := store.GetTraceHistogram(ctx, TraceFilters{ProjectIDs: []string{"p1"}, StartTime: &from, EndTime: &to}, 3600)
			require.NoError(t, err)
			require.Len(t, hist.Buckets, 2)
			assert.Equal(t, from, hist.Buckets[0].Timestamp)
			assert.EqualValues(t, 1, hist.Buckets[0].Count, "pre-epoch trace must land in the 23:00 bucket, not 00:00")
			assert.EqualValues(t, 0, hist.Buckets[1].Count)
		})
	}
}

// TestTracePaginationStableOnTimestampTies checks pagination stability across SQLite,
// Postgres, and ClickHouse when rows share the exact same timestamp.
func TestTracePaginationStableOnTimestampTies(t *testing.T) {
	for _, backend := range traceQABackends("evalsqa_trace_ties") {
		t.Run(backend.name, func(t *testing.T) {
			ctx := context.Background()
			store := backend.setup(t)
			tiedAt := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

			// 1. SearchTraces + SearchTraceSpans + SearchTraceSessions with tied start_time across projects.
			keys := []TraceKey{
				{ProjectID: "p1", TraceID: "t-a"},
				{ProjectID: "p1", TraceID: "t-b"},
				{ProjectID: "p2", TraceID: "t-a"},
				{ProjectID: "p2", TraceID: "t-b"},
			}
			for _, k := range keys {
				require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
					{ProjectID: k.ProjectID, TraceID: k.TraceID, SpanID: "s1", Source: TraceSourceOTel, StartTime: tiedAt, SessionID: "sess-tie"},
					{ProjectID: k.ProjectID, TraceID: k.TraceID, SpanID: "s2", Source: TraceSourceOTel, StartTime: tiedAt, SessionID: "sess-tie"},
				}))
				_, err := store.RecomputeTraceRollup(ctx, k.ProjectID, k.TraceID)
				require.NoError(t, err)
			}

			seenTraces := map[TraceKey]int{}
			for offset := 0; offset < len(keys); offset++ {
				page, err := store.SearchTraces(ctx, TraceFilters{}, PaginationOptions{Limit: 1, Offset: offset})
				require.NoError(t, err)
				assert.EqualValues(t, len(keys), page.Pagination.TotalCount)
				require.Len(t, page.Traces, 1)
				seenTraces[TraceKey{ProjectID: page.Traces[0].ProjectID, TraceID: page.Traces[0].TraceID}]++
			}
			assert.Len(t, seenTraces, len(keys), "SearchTraces must return every tied trace once")

			seenSpans := map[string]int{}
			for offset := 0; offset < len(keys)*2; offset++ {
				page, err := store.SearchTraceSpans(ctx, TraceFilters{}, PaginationOptions{Limit: 1, Offset: offset})
				require.NoError(t, err)
				assert.EqualValues(t, len(keys)*2, page.Pagination.TotalCount)
				require.Len(t, page.Spans, 1)
				sp := page.Spans[0]
				seenSpans[sp.ProjectID+"/"+sp.TraceID+"/"+sp.SpanID]++
			}
			assert.Len(t, seenSpans, len(keys)*2, "SearchTraceSpans must return every tied span once")

			seenSessions := map[string]int{}
			for offset := 0; offset < 2; offset++ {
				page, err := store.SearchTraceSessions(ctx, TraceFilters{}, PaginationOptions{Limit: 1, Offset: offset})
				require.NoError(t, err)
				assert.EqualValues(t, 2, page.Pagination.TotalCount)
				require.Len(t, page.Sessions, 1)
				seenSessions[page.Sessions[0].ProjectID+"/"+page.Sessions[0].SessionID]++
			}
			assert.Len(t, seenSessions, 2, "SearchTraceSessions must return every tied session once")

			// 2. SearchTraceScores with tied created_at.
			scoreIDs := []string{"sc-a", "sc-b", "sc-c", "sc-d"}
			scores := make([]*TraceScore, len(scoreIDs))
			for i, id := range scoreIDs {
				scores[i] = &TraceScore{ID: id, ProjectID: "p1", TraceID: "t-a", Name: "acc", Value: new(1.0), Source: TraceAuthorSDK, CreatedAt: tiedAt}
			}
			require.NoError(t, store.UpsertTraceScores(ctx, scores))
			seenScores := map[string]int{}
			for offset := 0; offset < len(scoreIDs); offset++ {
				page, err := store.SearchTraceScores(ctx, TraceScoreFilters{ProjectID: "p1"}, 1, offset)
				require.NoError(t, err)
				require.Len(t, page, 1)
				seenScores[page[0].ID]++
			}
			assert.Len(t, seenScores, len(scoreIDs), "SearchTraceScores must return every tied score once")

			// 3. ListTraceExperiments across two projects with tied created_at AND identical experiment ID.
			expPairs := []struct{ projectID, id string }{
				{"p1", "exp-same"},
				{"p2", "exp-same"},
				{"p3", "exp-same"},
				{"p4", "exp-same"},
			}
			for _, ep := range expPairs {
				require.NoError(t, store.RegisterTraceExperiment(ctx, &TraceExperiment{
					ProjectID: ep.projectID, ID: ep.id, Name: ep.projectID, Source: TraceSourceBraintrust, CreatedAt: tiedAt,
				}))
			}
			// Check the SQL ORDER BY includes project_id tiebreaker and paging returns all 4 distinct rows.
			// On Postgres, an unrelated UPDATE on the first returned row moves its heap tuple to the end;
			// without project_id in ORDER BY, subsequent pages can duplicate that row and skip another.
			seenExps := map[string]int{}
			for offset := 0; offset < len(expPairs); offset++ {
				page, err := store.ListTraceExperiments(ctx, nil, 1, offset)
				require.NoError(t, err)
				require.Len(t, page, 1)
				key := page[0].ProjectID + "/" + page[0].ID
				seenExps[key]++
				if offset == 0 && backend.name == "postgres" {
					require.NoError(t, store.db.WithContext(ctx).Model(&TraceExperiment{}).
						Where("project_id = ? AND id = ?", page[0].ProjectID, page[0].ID).
						UpdateColumn("description", "touched-between-pages").Error)
				}
			}
			assert.Len(t, seenExps, len(expPairs), "ListTraceExperiments must return every tied cross-project experiment once (got %v)", seenExps)
		})
	}
}

// TestFindTraceExperimentByNameReturnsTheNewestOfTheProjectAndSource pins that a name lookup
// returns the newest experiment of that name in the project and source, and ErrNotFound for a name
// only another project or source holds.
func TestFindTraceExperimentByNameReturnsTheNewestOfTheProjectAndSource(t *testing.T) {
	ctx := context.Background()
	store := newTraceTestStore(t)
	now := time.Now().UTC()
	for _, experiment := range []*TraceExperiment{
		{ProjectID: "p1", ID: "exp-old", Name: "nightly", Source: TraceSourceBraintrust, CreatedAt: now.Add(-2 * time.Hour)},
		{ProjectID: "p1", ID: "exp-new", Name: "nightly", Source: TraceSourceBraintrust, CreatedAt: now.Add(-time.Hour)},
		{ProjectID: "p1", ID: "run-newest", Name: "nightly", Source: TraceSourceLangfuse, CreatedAt: now},
		{ProjectID: "p2", ID: "exp-other", Name: "only-elsewhere", Source: TraceSourceBraintrust, CreatedAt: now},
	} {
		require.NoError(t, store.RegisterTraceExperiment(ctx, experiment))
	}
	found, err := store.FindTraceExperimentByName(ctx, "p1", "nightly", TraceSourceBraintrust)
	require.NoError(t, err)
	assert.Equal(t, "exp-new", found.ID)
	_, err = store.FindTraceExperimentByName(ctx, "p1", "only-elsewhere", TraceSourceBraintrust)
	assert.ErrorIs(t, err, ErrNotFound, "another project's experiment is not found")
	_, err = store.FindTraceExperimentByName(ctx, "p1", "missing", TraceSourceBraintrust)
	assert.ErrorIs(t, err, ErrNotFound)
}

// TestTraceSearchAndScoreQueriesBackends runs trace search, score means, score search,
// histogram, unicode folding, and tag escaping across SQLite, Postgres, and ClickHouse.
func TestTraceSearchAndScoreQueriesBackends(t *testing.T) {
	for _, backend := range traceQABackends("evalsqa_trace_search") {
		t.Run(backend.name, func(t *testing.T) {
			ctx := context.Background()
			store := backend.setup(t)
			base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
			end := base.Add(500 * time.Millisecond)

			require.NoError(t, store.UpsertTraceSpans(ctx, []*TraceSpan{
				{
					ProjectID: "p1", TraceID: "t1", SpanID: "s1", Source: TraceSourceOTel,
					Name: "Café Agent", Kind: TraceSpanKindLLM, Model: "gpt-4o",
					StartTime: base, EndTime: &end, TotalTokens: 100, Cost: new(0.01),
					TagsParsed: []string{`quote"tag`, `slash\tag`, "prod"}, SessionID: "sess-1", UserID: "u1",
					Input: `"Über input"`, Output: `"result"`,
				},
				{
					ProjectID: "p1", TraceID: "t2", SpanID: "s1", Source: TraceSourceOTel,
					Name: "other", Kind: TraceSpanKindTask, StartTime: base.Add(time.Minute), EndTime: &end,
					TagsParsed: []string{"xprod"}, SessionID: "sess-2",
				},
			}))
			_, err := store.RecomputeTraceRollup(ctx, "p1", "t1")
			require.NoError(t, err)
			_, err = store.RecomputeTraceRollup(ctx, "p1", "t2")
			require.NoError(t, err)

			// Whole-tag matching and quotes/backslashes inside tags.
			for _, tc := range []struct {
				tag  string
				want int
			}{
				{`quote"tag`, 1},
				{`slash\tag`, 1},
				{"prod", 1}, // must not match "xprod"
			} {
				res, err := store.SearchTraces(ctx, TraceFilters{ProjectIDs: []string{"p1"}, Tags: []string{tc.tag}}, PaginationOptions{})
				require.NoError(t, err, "tag=%s", tc.tag)
				assert.Len(t, res.Traces, tc.want, "tag=%s", tc.tag)
			}

			// Unicode case folding on search.
			res, err := store.SearchTraces(ctx, TraceFilters{ProjectIDs: []string{"p1"}, Search: "café"}, PaginationOptions{})
			require.NoError(t, err)
			assert.Len(t, res.Traces, 1, "unicode case fold on name")
			res, err = store.SearchTraces(ctx, TraceFilters{ProjectIDs: []string{"p1"}, Search: "über"}, PaginationOptions{})
			require.NoError(t, err)
			assert.Len(t, res.Traces, 1, "unicode case fold on input")

			// Scores: UpsertTraceScores, GetTraceScoreMeans, SearchTraceScores.
			require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
				{ID: "sc-1", ProjectID: "p1", TraceID: "t1", Name: "accuracy", Value: new(0.8), DataType: "NUMERIC", Source: TraceAuthorSDK, CreatedAt: base},
				{ID: "sc-2", ProjectID: "p1", TraceID: "t1", Name: "accuracy", Value: new(0.4), DataType: "NUMERIC", Source: TraceAuthorSDK, CreatedAt: base.Add(time.Second)},
				{ID: "sc-3", ProjectID: "p1", TraceID: "t2", Name: "accuracy", Value: new(1.0), DataType: "NUMERIC", Source: TraceAuthorHuman, CreatedAt: base.Add(2 * time.Second)},
				{ID: "sc-bool", ProjectID: "p1", TraceID: "t1", Name: "ok", Value: new(1.0), DataType: "BOOLEAN", Source: TraceAuthorSDK, CreatedAt: base.Add(3 * time.Second)},
				{ID: "sc-cat", ProjectID: "p1", TraceID: "t1", Name: "label", StringValue: "good", DataType: "CATEGORICAL", Source: TraceAuthorSDK, CreatedAt: base.Add(4 * time.Second)},
			}))

			means, err := store.GetTraceScoreMeans(ctx, TraceFilters{ProjectIDs: []string{"p1"}})
			require.NoError(t, err)
			// t1 mean = (0.8+0.4)/2 = 0.6, t2 mean = 1.0 -> overall mean = 0.8.
			assert.InDelta(t, 0.8, means["accuracy"], 1e-6)
			assert.InDelta(t, 1.0, means["ok"], 1e-6)

			scores, err := store.SearchTraceScores(ctx, TraceScoreFilters{
				ProjectID: "p1",
				Names:     []string{"accuracy"},
				DataTypes: []string{TraceScoreTypeNumeric},
				ValueMin:  new(0.5),
			}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, scores, 2)

			boolScores, err := store.SearchTraceScores(ctx, TraceScoreFilters{
				ProjectID:  "p1",
				DataTypes:  []string{TraceScoreTypeBoolean},
				BoolValues: []bool{true},
			}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, boolScores, 1)

			catScores, err := store.SearchTraceScores(ctx, TraceScoreFilters{
				ProjectID:    "p1",
				DataTypes:    []string{TraceScoreTypeCategorical},
				StringValues: []string{"good"},
			}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, catScores, 1)

			// Score moving from t1 to t2 marks t1 dirty (without FOR UPDATE failure on ClickHouse).
			require.NoError(t, store.UpsertTraceScores(ctx, []*TraceScore{
				{ID: "sc-2", ProjectID: "p1", TraceID: "t2", Name: "accuracy", Value: new(0.4), DataType: "NUMERIC", Source: TraceAuthorSDK, CreatedAt: base.Add(time.Second)},
			}))
			dirty, err := store.ListDirtyTraces(ctx, 10)
			require.NoError(t, err)
			var dirtyIDs []string
			for _, d := range dirty {
				dirtyIDs = append(dirtyIDs, d.TraceID)
			}
			assert.Contains(t, dirtyIDs, "t1", "moving a score away from t1 must mark t1 dirty")

			// Trace upload create/refresh/stale-renewal across backends.
			u1 := &TraceUpload{ID: "up-1", ProjectID: "p1", Source: TraceSourceBraintrust, Token: "tok-1", CreatedAt: base.Add(-2 * TraceUploadWindow)}
			require.NoError(t, store.CreateTraceUpload(ctx, u1))
			u1Renew := &TraceUpload{ID: "up-1", ProjectID: "p1", Source: TraceSourceBraintrust, Token: "tok-2", CreatedAt: base}
			require.NoError(t, store.CreateTraceUpload(ctx, u1Renew))
			assert.Equal(t, "tok-2", u1Renew.Token, "stale pending upload is renewed")
			u1Fresh := &TraceUpload{ID: "up-1", ProjectID: "p1", Source: TraceSourceBraintrust, Token: "tok-3", CreatedAt: base.Add(time.Second)}
			require.NoError(t, store.CreateTraceUpload(ctx, u1Fresh))
			assert.Equal(t, "tok-2", u1Fresh.Token, "fresh pending upload keeps its token")

			// Histogram on regular timestamps.
			from := base.Add(-time.Hour)
			to := base.Add(time.Hour)
			hist, err := store.GetTraceHistogram(ctx, TraceFilters{ProjectIDs: []string{"p1"}, StartTime: &from, EndTime: &to}, 3600)
			require.NoError(t, err)
			var histCount int64
			for _, b := range hist.Buckets {
				histCount += b.Count
			}
			assert.EqualValues(t, 2, histCount)
		})
	}
}
