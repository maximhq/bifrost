package logstore

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// seedKindModelTraces writes perProject traces in each of p1 and p2, each with a task root, an
// llm span on gpt-4o and three tool spans, and rolls them up.
func seedKindModelTraces(b *testing.B, store *RDBLogStore, perProject int) {
	b.Helper()
	ctx := context.Background()
	base := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	for _, project := range []string{"p1", "p2"} {
		for i := range perProject {
			traceID := fmt.Sprintf("%s-t%d", project, i)
			start := base.Add(time.Duration(i) * time.Minute)
			end := start.Add(2 * time.Second)
			spans := []*TraceSpan{
				{ProjectID: project, TraceID: traceID, SpanID: "root", Source: TraceSourceBraintrust, Name: "agent", Kind: TraceSpanKindTask, StartTime: start, EndTime: &end},
				{ProjectID: project, TraceID: traceID, SpanID: "llm", ParentSpanIDsParsed: []string{"root"}, Source: TraceSourceBraintrust, Name: "chat", Kind: TraceSpanKindLLM, Model: "gpt-4o", StartTime: start, EndTime: &end, TotalTokens: 100},
			}
			for tool := range 3 {
				spans = append(spans, &TraceSpan{ProjectID: project, TraceID: traceID, SpanID: fmt.Sprintf("tool-%d", tool), ParentSpanIDsParsed: []string{"root"}, Source: TraceSourceBraintrust, Name: "search", Kind: TraceSpanKindTool, StartTime: start, EndTime: &end})
			}
			require.NoError(b, store.UpsertTraceSpans(ctx, spans))
			_, err := store.RecomputeTraceRollup(ctx, project, traceID)
			require.NoError(b, err)
		}
	}
}

// BenchmarkSearchTracesByKindAndModel measures the trace list filtered by span kind and model,
// which reads trace_spans through a row-value IN subquery, against the same list without that
// filter. Each case checks once that it matches the traces it should before it is timed.
func BenchmarkSearchTracesByKindAndModel(b *testing.B) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(b.TempDir(), "traces.db")}, testLogger{})
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close(context.Background()) })
	const perProject = 60
	seedKindModelTraces(b, store, perProject)

	for _, bc := range []struct {
		name    string
		filters TraceFilters
		want    int64
	}{
		{"no_kind_filter", TraceFilters{ProjectIDs: []string{"p1"}}, perProject},
		{"one_project", TraceFilters{ProjectIDs: []string{"p1"}, Kinds: []string{TraceSpanKindLLM}, Models: []string{"gpt-4o"}}, perProject},
		{"all_projects", TraceFilters{Kinds: []string{TraceSpanKindLLM}, Models: []string{"gpt-4o"}}, 2 * perProject},
	} {
		b.Run(bc.name, func(b *testing.B) {
			result, err := store.SearchTraces(ctx, bc.filters, PaginationOptions{Limit: 50})
			require.NoError(b, err)
			require.Equal(b, bc.want, result.Pagination.TotalCount)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := store.SearchTraces(ctx, bc.filters, PaginationOptions{Limit: 50}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
