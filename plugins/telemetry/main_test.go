package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"hash/maphash"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	schemas "github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	"github.com/valyala/fasthttp"
)

// newTestPlugin builds a PrometheusPlugin on a fresh registry with no pricing manager (cost
// skipped) and no custom labels, so each test's counters start at zero and are unambiguous.
func newTestPlugin(t *testing.T) *PrometheusPlugin {
	t.Helper()
	p, err := Init(&Config{}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	return p
}

func TestVirtualKeyMetricLifecycle(t *testing.T) {
	ctx := context.Background()
	store, err := livestore.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err := store.LoadRecords(ctx, []livestore.Record{
		livestore.Rec(store.Collections.VirtualKeys, &registry.VirtualKey{ID: "vk-1", Name: "old-name"}),
		livestore.Rec(store.Collections.VirtualKeys, &registry.VirtualKey{ID: "vk-2", Name: "other-name"}),
	}); err != nil {
		t.Fatal(err)
	}
	p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Cleanup() })
	mainLabels := func(id, name string) []string {
		return getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{"virtual_key_id": id, "virtual_key_name": name})
	}
	p.UpstreamRequestsTotal.WithLabelValues(mainLabels("vk-1", "old-name")...).Inc()
	p.UpstreamRequestsTotal.WithLabelValues(mainLabels("vk-2", "other-name")...).Inc()
	// A renamed and older series is still removed by the immutable ID.
	p.InputTokensTotal.WithLabelValues(mainLabels("vk-1", "previous-name")...).Inc()
	requestCtx := newHookContext(schemas.ChatCompletionRequest)
	requestCtx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-1")
	requestCtx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyName, "old-name")
	if err := store.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-1", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	p.flushVirtualKeyDeletes()
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 1 {
		t.Fatalf("upstream series after delete = %d, want surviving sibling only", got)
	}
	if got := testutil.CollectAndCount(p.InputTokensTotal); got != 0 {
		t.Fatalf("token series after delete = %d, want 0", got)
	}

	response := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	response.PopulateExtraFields(schemas.ChatCompletionRequest, schemas.OpenAI, "mock", "mock")
	if _, _, err := p.PostLLMHook(requestCtx, response, nil); err != nil {
		t.Fatal(err)
	}
	waitForCounter(t, p.registry, "bifrost_upstream_requests_total", 2)
	families, err := p.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if (label.GetName() == "virtual_key_id" && label.GetValue() == "vk-1") ||
					(label.GetName() == "virtual_key_name" && label.GetValue() == "old-name") {
					t.Fatalf("late observation restored a deleted key label in %s", family.GetName())
				}
			}
		}
	}
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 2 {
		t.Fatalf("late no-key emission series count = %d, want sibling plus no-key", got)
	}

	if err := p.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if err := store.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-2", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 2 {
		t.Fatalf("cleanup left the old collector subscribed: series count = %d, want 2", got)
	}
}

func TestVirtualKeyMetricRemovalDuringObservation(t *testing.T) {
	ctx := context.Background()
	store, err := livestore.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err := store.LoadRecords(ctx, []livestore.Record{
		livestore.Rec(store.Collections.VirtualKeys, &registry.VirtualKey{ID: "vk-race", Name: "race-name"}),
	}); err != nil {
		t.Fatal(err)
	}
	p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Cleanup() })
	labels := getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{"virtual_key_id": "vk-race", "virtual_key_name": "race-name"})

	// The pre-check sees the key, then the removal and its subscriber delete finish before the
	// observation is recorded, so the write recreates a series for the deleted key.
	labels, pending := p.virtualKeyMetricLabels(labels, p.virtualKeyLabels.bifrost)
	if pending.id != "vk-race" {
		t.Fatalf("pending = %q, want the live key id", pending.id)
	}
	if err := store.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-race", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	p.flushVirtualKeyDeletes()
	p.UpstreamRequestsTotal.WithLabelValues(labels...).Inc()
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 1 {
		t.Fatalf("series before the post-check = %d, want the recreated one", got)
	}
	p.settleVirtualKeyMetrics(pending)
	p.flushVirtualKeyDeletes()

	families, err := p.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "virtual_key_id" && label.GetValue() == "vk-race" {
					t.Fatalf("series for a deleted key survived in %s", family.GetName())
				}
			}
		}
	}
}

// TestVirtualKeyMetricSeriesTrackActiveKeys churns virtual keys through the request hook and checks
// that the registry's series count depends on the keys alive now, not on how many keys were ever
// used: every round leaves the same number of series behind, whatever the round number.
func TestVirtualKeyMetricSeriesTrackActiveKeys(t *testing.T) {
	const rounds = 200
	ctx := context.Background()
	store, err := livestore.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	records := make([]livestore.Record, 0, rounds)
	for i := range rounds {
		n := strconv.Itoa(i)
		records = append(records, livestore.Rec(store.Collections.VirtualKeys, &registry.VirtualKey{ID: "vk-" + n, Name: "key-" + n}))
	}
	if err := store.LoadRecords(ctx, records); err != nil {
		t.Fatal(err)
	}
	p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Cleanup() })

	seriesAndKeys := func() (series int, keys map[string]struct{}) {
		families, err := p.registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		keys = map[string]struct{}{}
		for _, family := range families {
			series += len(family.GetMetric())
			for _, metric := range family.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "virtual_key_id" && label.GetValue() != "" {
						keys[label.GetValue()] = struct{}{}
					}
				}
			}
		}
		return series, keys
	}

	liveSeries, idleSeries := -1, -1
	for i := range rounds {
		n := strconv.Itoa(i)
		requestCtx := newHookContext(schemas.ChatCompletionRequest)
		requestCtx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-"+n)
		requestCtx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyName, "key-"+n)
		response := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 5, CompletionTokens: 7, TotalTokens: 12},
		}}
		response.PopulateExtraFields(schemas.ChatCompletionRequest, schemas.OpenAI, "mock", "mock")
		if _, _, err := p.PostLLMHook(requestCtx, response, nil); err != nil {
			t.Fatal(err)
		}
		// The output token counter is the last series the hook's metrics goroutine writes for a
		// chat response without cache usage, so once it reads 7 the round's series are all in.
		waitForCounter(t, p.registry, "bifrost_output_tokens_total", 7)

		series, keys := seriesAndKeys()
		if len(keys) != 1 {
			t.Fatalf("round %d: %d virtual keys carry series while one is alive", i, len(keys))
		}
		if liveSeries == -1 {
			liveSeries = series
		} else if series != liveSeries {
			t.Fatalf("round %d: %d series with one key alive, round 0 had %d", i, series, liveSeries)
		}

		if err := store.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-" + n, Remove: true}}); err != nil {
			t.Fatal(err)
		}
		p.flushVirtualKeyDeletes()
		series, keys = seriesAndKeys()
		if len(keys) != 0 {
			t.Fatalf("round %d: deleted keys still carry series: %v", i, keys)
		}
		if idleSeries == -1 {
			idleSeries = series
		} else if series != idleSeries {
			t.Fatalf("round %d: %d series with no key alive, round 0 had %d", i, series, idleSeries)
		}
	}
}

func BenchmarkVirtualKeyMetricGuard(b *testing.B) {
	store, err := livestore.New()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(store.Close)
	if err := store.LoadRecords(context.Background(), []livestore.Record{
		livestore.Rec(store.Collections.VirtualKeys, &registry.VirtualKey{ID: "key"}),
	}); err != nil {
		b.Fatal(err)
	}
	p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = p.Cleanup() })
	for caseName, id := range map[string]string{"unkeyed": "", "active": "key"} {
		b.Run(caseName, func(b *testing.B) {
			labels := getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{"virtual_key_id": id})
			b.ReportAllocs()
			for b.Loop() {
				_, pending := p.virtualKeyMetricLabels(labels, p.virtualKeyLabels.bifrost)
				p.settleVirtualKeyMetrics(pending)
			}
		})
	}
	b.Run("active-parallel", func(b *testing.B) {
		labels := getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{"virtual_key_id": "key"})
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_, pending := p.virtualKeyMetricLabels(labels, p.virtualKeyLabels.bifrost)
				p.settleVirtualKeyMetrics(pending)
			}
		})
	})
}

// newKeyLabelPlugin is newTestPlugin with the virtual key labels turned on.
func newKeyLabelPlugin(t *testing.T) *PrometheusPlugin {
	t.Helper()
	p, err := Init(&Config{VirtualKeyLabelsEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	return p
}

// newHookContext returns a BifrostContext primed the way the plugin pipeline primes it before
// PostLLMHook: PreLLMHook has run, so startTimeKey and activeRequestTypeKey are set. Without
// startTimeKey, PostLLMHook logs a warning and records nothing.
func newHookContext(reqType schemas.RequestType) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(time.Minute))
	ctx.SetValue(startTimeKey, time.Now())
	ctx.SetValue(activeRequestTypeKey, reqType)
	return ctx
}

// counterTotal gathers the named counter family from the registry and sums every series'
// value. Summing over labels keeps the assertion independent of the exact label ordering.
func counterTotal(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range fams {
		if mf.GetName() != name {
			continue
		}
		var sum float64
		for _, m := range mf.GetMetric() {
			sum += m.GetCounter().GetValue()
		}
		return sum
	}
	return 0
}

// waitForCounter polls until the named counter reaches want (PostLLMHook records tokens in a
// background goroutine, so the write is not synchronous with the hook returning).
func waitForCounter(t *testing.T, reg *prometheus.Registry, name string, want float64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if got := counterTotal(t, reg, name); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("counter %s = %v, want %v (timed out)", name, counterTotal(t, reg, name), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// usageCase describes one usage-bearing response type and the input/output tokens the plugin
// must record for it.
type usageCase struct {
	name     string
	reqType  schemas.RequestType
	response *schemas.BifrostResponse
	wantIn   float64
	wantOut  float64
}

// tokenUsageCases enumerates every non-streaming, usage-bearing response type that the logging
// plugin records token usage for in plugins/logging/operations.go (applyNonStreamingOutputToEntry).
// Telemetry MUST record tokens for the same set, or Bifrost logs will report usage that never
// reaches the Prometheus counters (and therefore Grafana) — the Grafana-vs-logs mismatch.
//
// When logging learns a new usage-bearing response type, add it here AND to the switch in
// PostLLMHook; this list is the contract between the two plugins.
func tokenUsageCases() []usageCase {
	return []usageCase{
		{
			name:    "chat",
			reqType: schemas.ChatCompletionRequest,
			response: &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
				Usage: &schemas.BifrostLLMUsage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18},
			}},
			wantIn: 11, wantOut: 7,
		},
		{
			name:    "text_completion",
			reqType: schemas.TextCompletionRequest,
			response: &schemas.BifrostResponse{TextCompletionResponse: &schemas.BifrostTextCompletionResponse{
				Usage: &schemas.BifrostLLMUsage{PromptTokens: 5, CompletionTokens: 3, TotalTokens: 8},
			}},
			wantIn: 5, wantOut: 3,
		},
		{
			name:    "responses",
			reqType: schemas.ResponsesRequest,
			response: &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
				Usage: &schemas.ResponsesResponseUsage{InputTokens: 9, OutputTokens: 4, TotalTokens: 13},
			}},
			wantIn: 9, wantOut: 4,
		},
		{
			name:    "embedding",
			reqType: schemas.EmbeddingRequest,
			response: &schemas.BifrostResponse{EmbeddingResponse: &schemas.BifrostEmbeddingResponse{
				Usage: &schemas.BifrostLLMUsage{PromptTokens: 6, CompletionTokens: 0, TotalTokens: 6},
			}},
			wantIn: 6, wantOut: 0,
		},
		// --- The three below regressed the Grafana-vs-logs parity before the fix. ---
		{
			name:    "compaction",
			reqType: schemas.CompactionRequest,
			response: &schemas.BifrostResponse{CompactionResponse: &schemas.BifrostCompactionResponse{
				Usage: &schemas.ResponsesResponseUsage{InputTokens: 20, OutputTokens: 8, TotalTokens: 28},
			}},
			wantIn: 20, wantOut: 8,
		},
		{
			name:    "image_generation",
			reqType: schemas.ImageGenerationRequest,
			response: &schemas.BifrostResponse{ImageGenerationResponse: &schemas.BifrostImageGenerationResponse{
				Usage: &schemas.ImageUsage{InputTokens: 15, OutputTokens: 2, TotalTokens: 17},
			}},
			wantIn: 15, wantOut: 2,
		},
		{
			name:    "passthrough",
			reqType: schemas.PassthroughRequest,
			response: &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{
				PassthroughUsage: &schemas.BifrostPassthroughUsage{
					LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 30, CompletionTokens: 12, TotalTokens: 42},
				},
			}},
			wantIn: 30, wantOut: 12,
		},
	}
}

// TestTokenExtractionParityWithLogging is the regression guard for the customer-reported
// Grafana-vs-Bifrost-logs usage mismatch: it drives PostLLMHook with one response per
// usage-bearing type that logging records, and asserts bifrost_input_tokens_total /
// bifrost_output_tokens_total reflect the exact token counts. A response type that logging
// records but PostLLMHook's switch omits records zero here and fails the test.
func TestTokenExtractionParityWithLogging(t *testing.T) {
	for _, tc := range tokenUsageCases() {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t)
			tc.response.PopulateExtraFields(tc.reqType, schemas.ModelProvider("openai"), "test-model", "test-model")

			ctx := newHookContext(tc.reqType)
			if _, _, err := p.PostLLMHook(ctx, tc.response, nil); err != nil {
				t.Fatalf("PostLLMHook: %v", err)
			}

			waitForCounter(t, p.registry, "bifrost_input_tokens_total", tc.wantIn)
			waitForCounter(t, p.registry, "bifrost_output_tokens_total", tc.wantOut)
		})
	}
}

// TestCancelledStreamRecordsBilledUsage pins Prometheus to the BilledUsage that logging and
// governance already bill on a mid-stream cancel: a terminal error with no result must still
// add its tokens, cache tokens and cost, not just the error count.
func TestCancelledStreamRecordsBilledUsage(t *testing.T) {
	ds := testDatasheet(t, nil)
	ds.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
		{Model: "claude-test", Provider: string(schemas.Anthropic), Mode: "chat", InputCostPerToken: new(3e-6), OutputCostPerToken: new(15e-6)},
	})
	mc := catalogWithDatasheetForTest(t, ds)
	p, err := Init(&Config{}, mc, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Anthropic message_start usage: exact input and cache tokens, placeholder output token.
	billed := &schemas.BifrostLLMUsage{
		PromptTokens:     30,
		CompletionTokens: 1,
		TotalTokens:      31,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:        6,
			CachedWriteTokens:       4,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{CachedWriteTokens5m: 4},
		},
	}
	cancelErr := &schemas.BifrostError{
		StatusCode: new(499),
		Error:      &schemas.ErrorField{Message: "Request cancelled: client disconnected", Type: new(schemas.RequestCancelled)},
	}
	cancelErr.ExtraFields.RequestType = schemas.ChatCompletionStreamRequest
	cancelErr.ExtraFields.Provider = schemas.Anthropic
	cancelErr.ExtraFields.OriginalModelRequested = "claude-test"
	cancelErr.ExtraFields.BilledUsage = billed

	ctx := newHookContext(schemas.ChatCompletionStreamRequest)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	if _, _, err := p.PostLLMHook(ctx, nil, cancelErr); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}

	waitForCounter(t, p.registry, "bifrost_error_requests_total", 1)
	waitForCounter(t, p.registry, "bifrost_input_tokens_total", 30)
	waitForCounter(t, p.registry, "bifrost_output_tokens_total", 1)
	waitForCounter(t, p.registry, "bifrost_cache_read_input_tokens_total", 6)
	waitForCounter(t, p.registry, "bifrost_cache_write_input_tokens_total", 4)
	waitForCounter(t, p.registry, "bifrost_cache_write_input_tokens_5m_total", 4)

	wantCost := mc.CalculateCostForUsage(billed, schemas.Anthropic, "claude-test", schemas.ChatCompletionStreamRequest, nil)
	if wantCost <= 0 {
		t.Fatalf("CalculateCostForUsage = %v, want > 0 (pricing row not matched)", wantCost)
	}
	waitForCounter(t, p.registry, "bifrost_cost_total", wantCost)
}

// TestCancelledStreamPricesResolvedModel pins billed-usage pricing to the wire model, matching
// the logs table: the requested model is an unpriced alias name, or the primary's model on a
// fallback attempt, and pricing it records zero cost.
func TestCancelledStreamPricesResolvedModel(t *testing.T) {
	cases := []struct {
		name      string
		requested string
	}{
		{name: "key alias", requested: "fast"},
		{name: "fallback attempt", requested: "gpt-test"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ds := testDatasheet(t, nil)
			ds.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
				{Model: "claude-test", Provider: string(schemas.Anthropic), Mode: "chat", InputCostPerToken: new(3e-6), OutputCostPerToken: new(15e-6)},
			})
			mc := catalogWithDatasheetForTest(t, ds)
			p, err := Init(&Config{}, mc, bifrost.NewDefaultLogger(schemas.LogLevelError))
			if err != nil {
				t.Fatalf("Init: %v", err)
			}

			billed := &schemas.BifrostLLMUsage{PromptTokens: 30, CompletionTokens: 1, TotalTokens: 31}
			cancelErr := &schemas.BifrostError{
				StatusCode: new(499),
				Error:      &schemas.ErrorField{Message: "Request cancelled: client disconnected", Type: new(schemas.RequestCancelled)},
			}
			cancelErr.ExtraFields.RequestType = schemas.ChatCompletionStreamRequest
			cancelErr.ExtraFields.Provider = schemas.Anthropic
			cancelErr.ExtraFields.OriginalModelRequested = tc.requested
			cancelErr.ExtraFields.ResolvedModelUsed = "claude-test"
			cancelErr.ExtraFields.BilledUsage = billed

			ctx := newHookContext(schemas.ChatCompletionStreamRequest)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			if _, _, err := p.PostLLMHook(ctx, nil, cancelErr); err != nil {
				t.Fatalf("PostLLMHook: %v", err)
			}

			wantCost := mc.CalculateCostForUsage(billed, schemas.Anthropic, "claude-test", schemas.ChatCompletionStreamRequest, nil)
			if wantCost <= 0 {
				t.Fatalf("CalculateCostForUsage = %v, want > 0 (pricing row not matched)", wantCost)
			}
			waitForCounter(t, p.registry, "bifrost_cost_total", wantCost)
		})
	}
}

// TestDroppedRequestSkipsUpstreamMetrics pins that a request dropped on a full queue counts as
// an error but not as upstream traffic, while any other 503 still counts as both.
func TestDroppedRequestSkipsUpstreamMetrics(t *testing.T) {
	cases := []struct {
		name         string
		errType      string
		wantUpstream float64
	}{
		{"request_dropped skips upstream metrics", schemas.RequestDropped, 0},
		{"a provider 503 still counts as upstream", "overloaded_error", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t)
			bErr := &schemas.BifrostError{
				StatusCode: new(503),
				Error:      &schemas.ErrorField{Message: "unavailable", Type: new(tc.errType)},
			}
			bErr.PopulateExtraFields(schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4o", "gpt-4o")
			// Upstream latency is only observed when the attempt timed an outbound call.
			ctx := newHookContext(schemas.ChatCompletionRequest)
			ctx.ResetUpstreamLatency()
			runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() {
				schemas.AddUpstreamLatency(ctx, 40*time.Millisecond)
			}, nil, bErr)
			// The upstream metrics are written before this counter in the same goroutine.
			waitForCounter(t, p.registry, "bifrost_error_requests_total", 1)

			if got := counterTotal(t, p.registry, "bifrost_upstream_requests_total"); got != tc.wantUpstream {
				t.Errorf("bifrost_upstream_requests_total = %v, want %v", got, tc.wantUpstream)
			}
			for _, name := range []string{"bifrost_upstream_latency_seconds", "bifrost_request_retries"} {
				if got := histogramSampleCount(t, p.registry, name); float64(got) != tc.wantUpstream {
					t.Errorf("%s sample count = %d, want %v", name, got, tc.wantUpstream)
				}
			}
		})
	}
}

// TestPostLLMHookRequiresStartTime asserts the documented early-return: without startTimeKey in
// context (PreLLMHook never ran) PostLLMHook records nothing rather than panicking or recording
// with a bogus latency.
func TestPostLLMHookRequiresStartTime(t *testing.T) {
	p := newTestPlugin(t)
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10},
	}}
	resp.PopulateExtraFields(schemas.ChatCompletionRequest, "openai", "m", "m")

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(time.Minute))
	// Deliberately omit startTimeKey.
	if _, _, err := p.PostLLMHook(ctx, resp, nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	// Give any (incorrectly-spawned) goroutine a chance to write before asserting zero.
	time.Sleep(50 * time.Millisecond)
	if got := counterTotal(t, p.registry, "bifrost_input_tokens_total"); got != 0 {
		t.Errorf("input tokens = %v, want 0 (no start time -> no recording)", got)
	}
}

// TestMetricsEnabledGating covers the pull-gateway (/metrics scrape) on/off switch: default-on
// when the config omits the field (back-compat), and honoring an explicit value.
// TestRoutingEmbeddingCounters: a response stamped with routing metadata increments
// bifrost_routing_embedding_requests_total regardless of the count_toward_budgets
// flag — the flag only controls budget folding (CalculateCost), never telemetry.
// Cost stays unrecorded here because the test plugin has no pricing manager;
// the routing embedding cost math is covered in modelcatalog's datasheet tests.
func TestRoutingEmbeddingCounters(t *testing.T) {
	for _, countTowardBudgets := range []bool{false, true} {
		p := newTestPlugin(t)

		provider := "openai"
		model := "text-embedding-3-small"
		inputTokens := 42
		resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingMetadata: &schemas.BifrostRoutingMetadata{
					Calls: []schemas.BifrostRoutingCall{{
						ProviderUsed:       &provider,
						ModelUsed:          &model,
						InputTokens:        &inputTokens,
						CountTowardBudgets: countTowardBudgets,
					}},
				},
			},
		}}
		resp.PopulateExtraFields(schemas.ChatCompletionRequest, schemas.ModelProvider(provider), model, model)

		ctx := newHookContext(schemas.ChatCompletionRequest)
		if _, _, err := p.PostLLMHook(ctx, resp, nil); err != nil {
			t.Fatalf("PostLLMHook (flag=%v): %v", countTowardBudgets, err)
		}

		waitForCounter(t, p.registry, "bifrost_routing_embedding_requests_total", 1)
		if got := counterTotalWithLabel(t, p.registry, "bifrost_routing_embedding_requests_total", "phase", "request"); got != 1 {
			t.Fatalf("request-phase requests counter = %v, want 1", got)
		}
		if got := counterTotal(t, p.registry, "bifrost_routing_embedding_cost_total"); got != 0 {
			t.Fatalf("cost counter without pricing manager = %v, want 0", got)
		}
	}
}

// TestRoutingCountersRecordBothSemanticAndLLMCalls pins the fix for the bug
// where a request that classified via semantic and then fell back to the llm
// classifier lost the embedding's telemetry: both calls in one routing metadata record
// stamp must each increment their own counter family, not just the last one
// written.
func TestRoutingCountersRecordBothSemanticAndLLMCalls(t *testing.T) {
	p := newTestPlugin(t)

	embedProvider, embedModel, embedTokens := "openai", "text-embedding-3-small", 42
	llmProvider, llmModel, llmInput, llmOutput := "anthropic", "claude-haiku-4-5", 30, 5
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18},
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType: schemas.ChatCompletionRequest,
			RoutingMetadata: &schemas.BifrostRoutingMetadata{
				Calls: []schemas.BifrostRoutingCall{
					{ProviderUsed: &embedProvider, ModelUsed: &embedModel, InputTokens: &embedTokens},
					{ProviderUsed: &llmProvider, ModelUsed: &llmModel, InputTokens: &llmInput, OutputTokens: &llmOutput},
				},
			},
		},
	}}
	resp.PopulateExtraFields(schemas.ChatCompletionRequest, schemas.ModelProvider(embedProvider), embedModel, embedModel)

	ctx := newHookContext(schemas.ChatCompletionRequest)
	if _, _, err := p.PostLLMHook(ctx, resp, nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}

	waitForCounter(t, p.registry, "bifrost_routing_llm_requests_total", 1)
	if got := counterTotalWithLabel(t, p.registry, "bifrost_routing_embedding_requests_total", "phase", "request"); got != 1 {
		t.Fatalf("embedding requests counter = %v, want 1", got)
	}
	if got := counterTotal(t, p.registry, "bifrost_routing_llm_requests_total"); got != 1 {
		t.Fatalf("llm requests counter = %v, want 1 (must not be shadowed by the embed call)", got)
	}
}

// TestObserveWarmupRoutingEmbedding: warmup embeds report through the direct
// observer method (no request/response exists for them) and land under
// phase="warmup", separate from the request-phase series. Cost stays
// unrecorded without a pricing manager, same as the request phase.
func TestObserveWarmupRoutingEmbedding(t *testing.T) {
	p := newTestPlugin(t)

	p.ObserveWarmupRoutingEmbedding("openai", "text-embedding-3-small", 7)
	p.ObserveWarmupRoutingEmbedding("openai", "text-embedding-3-small", 9)

	if got := counterTotalWithLabel(t, p.registry, "bifrost_routing_embedding_requests_total", "phase", "warmup"); got != 2 {
		t.Fatalf("warmup-phase requests counter = %v, want 2", got)
	}
	if got := counterTotalWithLabel(t, p.registry, "bifrost_routing_embedding_requests_total", "phase", "request"); got != 0 {
		t.Fatalf("request-phase requests counter = %v, want 0 (warmup must not leak into it)", got)
	}
	if got := counterTotal(t, p.registry, "bifrost_routing_embedding_cost_total"); got != 0 {
		t.Fatalf("cost counter without pricing manager = %v, want 0", got)
	}
}

// counterTotalWithLabel sums every series of the named counter family whose
// labels include name=value.
func counterTotalWithLabel(t *testing.T, reg *prometheus.Registry, name, labelName, labelValue string) float64 {
	t.Helper()
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var sum float64
	for _, mf := range fams {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == labelName && lp.GetValue() == labelValue {
					sum += m.GetCounter().GetValue()
					break
				}
			}
		}
	}
	return sum
}

// TestRoutingEmbeddingCountersAbsentWithoutStamp: responses without routing metadata
// (no routing embed ran) must not touch the routing counters.
func TestRoutingEmbeddingCountersAbsentWithoutStamp(t *testing.T) {
	p := newTestPlugin(t)

	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18},
	}}
	resp.PopulateExtraFields(schemas.ChatCompletionRequest, "openai", "test-model", "test-model")

	ctx := newHookContext(schemas.ChatCompletionRequest)
	if _, _, err := p.PostLLMHook(ctx, resp, nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}

	// Token counters record after the routing check in the same goroutine, so
	// once they land we know the routing check already ran without recording.
	waitForCounter(t, p.registry, "bifrost_input_tokens_total", 11)
	if got := counterTotal(t, p.registry, "bifrost_routing_embedding_requests_total"); got != 0 {
		t.Fatalf("routing requests counter = %v, want 0", got)
	}
}

func TestMetricsEnabledGating(t *testing.T) {
	cases := []struct {
		name string
		set  *bool
		want bool
	}{
		{"default omitted -> on", nil, true},
		{"explicit true", boolPtr(true), true},
		{"explicit false", boolPtr(false), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Init(&Config{MetricsEnabled: tc.set}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			if got := p.IsMetricsEnabled(); got != tc.want {
				t.Errorf("IsMetricsEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestMarshalConfigForStorageKeepsToggles guards the hand-maintained storage whitelist
// (Config.MarshalForStorage's configStorage struct): a toggle added to Config must be
// added there too, or it is silently dropped on save and the UI reverts it. Every *bool
// field on Config is enumerated by reflection so a new toggle cannot escape this test,
// which is how overhead_breakdown_enabled and later user_labels_enabled both regressed.
func TestMarshalConfigForStorageKeepsToggles(t *testing.T) {
	p := newTestPlugin(t)
	ct := reflect.TypeOf(Config{})
	for i := 0; i < ct.NumField(); i++ {
		f := ct.Field(i)
		if f.Type.Kind() != reflect.Ptr || f.Type.Elem().Kind() != reflect.Bool {
			continue
		}
		key := strings.Split(f.Tag.Get("json"), ",")[0]
		if key == "" || key == "-" {
			t.Fatalf("Config.%s is a toggle with no json tag", f.Name)
		}
		// Both values: omitempty would hide a dropped field if only false were sent.
		for _, want := range []bool{true, false} {
			out, err := p.MarshalConfigForStorage(map[string]any{key: want})
			if err != nil {
				t.Fatalf("MarshalConfigForStorage(%s=%v): %v", key, want, err)
			}
			got, ok := out[key].(bool)
			if !ok {
				t.Errorf("%s dropped by storage whitelist (Config.%s): got %v (%T), want %v", key, f.Name, out[key], out[key], want)
				continue
			}
			if got != want {
				t.Errorf("%s = %v after storage round-trip, want %v", key, got, want)
			}
		}
	}
}

// TestCleanupIdempotent guards the shutdown crash: the plugin is registered under several
// types, so Cleanup runs more than once. With the overhead sweeper enabled, a second call
// must not double-close its stop channel. Also covers the disabled path (no sweeper).
func TestCleanupIdempotent(t *testing.T) {
	log := bifrost.NewDefaultLogger(schemas.LogLevelError)
	for _, enabled := range []bool{true, false} {
		p, err := Init(&Config{OverheadBreakdownEnabled: boolPtr(enabled)}, nil, log)
		if err != nil {
			t.Fatalf("Init(enabled=%v): %v", enabled, err)
		}
		if err := p.Cleanup(); err != nil {
			t.Fatalf("Cleanup 1 (enabled=%v): %v", enabled, err)
		}
		// Second call must not panic on a closed channel.
		if err := p.Cleanup(); err != nil {
			t.Fatalf("Cleanup 2 (enabled=%v): %v", enabled, err)
		}
	}
}

// TestGetMetricsGathererCombinesRegistries asserts the /metrics scrape gatherer exposes both
// Bifrost metrics (from p.registry) and the Go/process runtime collectors (from p.systemRegistry).
func TestGetMetricsGathererCombinesRegistries(t *testing.T) {
	p := newTestPlugin(t)
	// Record one Bifrost metric so its family is present in the gather output.
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2},
	}}
	resp.PopulateExtraFields(schemas.ChatCompletionRequest, "openai", "m", "m")
	ctx := newHookContext(schemas.ChatCompletionRequest)
	if _, _, err := p.PostLLMHook(ctx, resp, nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	waitForCounter(t, p.registry, "bifrost_input_tokens_total", 1)

	fams, err := p.GetMetricsGatherer().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	present := map[string]bool{}
	for _, mf := range fams {
		present[mf.GetName()] = true
	}
	if !present["bifrost_input_tokens_total"] {
		t.Error("/metrics gatherer missing Bifrost metric bifrost_input_tokens_total")
	}
	if !present["go_goroutines"] {
		t.Error("/metrics gatherer missing Go runtime collector go_goroutines (systemRegistry not combined)")
	}
}

// TestPushGatewayLifecycle covers the push-gateway config plumbing: defaults are applied, the
// running flag toggles, and re-enabling replaces the previous pusher cleanly.
func TestPushGatewayLifecycle(t *testing.T) {
	p := newTestPlugin(t)
	if p.IsPushGatewayRunning() {
		t.Fatal("push gateway should not be running before EnablePushGateway")
	}

	cfg := &PushGatewayConfig{
		Enabled:        true,
		PushGatewayURL: schemas.NewSecretVar("http://127.0.0.1:0"), // never actually reached in this test
	}
	if err := p.EnablePushGateway(cfg); err != nil {
		t.Fatalf("EnablePushGateway: %v", err)
	}
	defer p.DisablePushGateway()

	if !p.IsPushGatewayRunning() {
		t.Error("push gateway should be running after EnablePushGateway")
	}
	got := p.GetPushGatewayConfig()
	if got.JobName != "bifrost" {
		t.Errorf("default JobName = %q, want bifrost", got.JobName)
	}
	if got.PushInterval != 15 {
		t.Errorf("default PushInterval = %d, want 15", got.PushInterval)
	}
	if got.InstanceID == "" {
		t.Error("default InstanceID should be the hostname, got empty")
	}

	// Re-enable must stop the previous loop and start a new one without leaking / hanging.
	if err := p.EnablePushGateway(cfg); err != nil {
		t.Fatalf("re-EnablePushGateway: %v", err)
	}
	if !p.IsPushGatewayRunning() {
		t.Error("push gateway should still be running after re-enable")
	}

	p.DisablePushGateway()
	if p.IsPushGatewayRunning() {
		t.Error("push gateway should be stopped after DisablePushGateway")
	}
}

// TestPushGatewayPushesBifrostButNotRuntimeCollectors stands up a fake push gateway and asserts
// the initial push carries Bifrost metrics but NOT the Go/process runtime collectors — the
// documented reason those live in a separate registry (they would collide with the gateway's own
// go_/process_ series). This exercises the real push path end-to-end without a live gateway.
func TestPushGatewayPushesBifrostButNotRuntimeCollectors(t *testing.T) {
	p := newTestPlugin(t)

	// Record a Bifrost metric so the push has a non-trivial payload.
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5},
	}}
	resp.PopulateExtraFields(schemas.ChatCompletionRequest, "openai", "m", "m")
	if _, _, err := p.PostLLMHook(newHookContext(schemas.ChatCompletionRequest), resp, nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	waitForCounter(t, p.registry, "bifrost_input_tokens_total", 3)

	// A family that spans several batches must still reach the gateway as one family.
	for i := range 2*scrapeBatch + 7 {
		p.ObserveWarmupRoutingEmbedding("openai", "model-"+strconv.Itoa(i), 0)
	}

	type pushed struct {
		method, path, contentType, encoding, user string
		length                                    int64
		body                                      []byte
	}
	pushes := make(chan pushed, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		user, _, _ := r.BasicAuth()
		select {
		case pushes <- pushed{r.Method, r.URL.EscapedPath(), r.Header.Get("Content-Type"), r.Header.Get("Content-Encoding"), user, r.ContentLength, body}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := &PushGatewayConfig{
		Enabled:        true,
		PushGatewayURL: schemas.NewSecretVar(srv.URL),
		InstanceID:     "gw-1",
		PushInterval:   3600, // long, so only the immediate initial push fires during the test
		BasicAuth:      &BasicAuthConfig{Username: schemas.NewSecretVar("pusher"), Password: schemas.NewSecretVar("secret")},
	}
	if err := p.EnablePushGateway(cfg); err != nil {
		t.Fatalf("EnablePushGateway: %v", err)
	}
	defer p.DisablePushGateway()

	select {
	case got := <-pushes:
		if got.method != http.MethodPut || got.path != "/metrics/job/bifrost/instance/gw-1" {
			t.Errorf("push was %s %s, want PUT /metrics/job/bifrost/instance/gw-1", got.method, got.path)
		}
		if got.contentType != "text/plain; version=0.0.4; charset=utf-8" || got.encoding != "gzip" {
			t.Errorf("push was sent as %q with encoding %q, want gzip-compressed text", got.contentType, got.encoding)
		}
		if got.user != "pusher" {
			t.Errorf("basic auth user = %q, want pusher", got.user)
		}
		// Streamed: the length is not known when the request starts.
		if got.length != -1 {
			t.Errorf("Content-Length = %d, want a chunked body", got.length)
		}
		body := gunzip(t, got.body)
		if bytes.Contains(body, []byte("go_goroutines")) || bytes.Contains(body, []byte("process_cpu_seconds_total")) {
			t.Error("pushed payload unexpectedly contains Go/process runtime collectors (should be push-excluded)")
		}
		// The same families, one header each and the same lines as a gather of the registry.
		// Scraping it would add to the http_* metrics, so the registry is encoded directly.
		mfs, err := p.registry.Gather()
		if err != nil {
			t.Fatalf("Gather: %v", err)
		}
		var want bytes.Buffer
		if _, err := encodeMetrics(&want, mfs, nil, expfmt.NewFormat(expfmt.TypeTextPlain), false); err != nil {
			t.Fatalf("encodeMetrics: %v", err)
		}
		families, lines := scrapeShape(body)
		wantFamilies, wantLines := scrapeShape(want.Bytes())
		if len(families) == 0 || !slices.Equal(families, wantFamilies) {
			t.Errorf("pushed families = %q, registry holds %q", families, wantFamilies)
		}
		if !slices.Equal(lines, wantLines) {
			t.Errorf("pushed lines differ from the registry's: got %d, want %d", len(lines), len(wantLines))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fake push gateway received no push within 5s")
	}
}

func TestPushGatewayFinalPushDrainsVirtualKeyDeletes(t *testing.T) {
	// Both keys stay in the store, so the sweep keeps their series and only the drain of the
	// queued id can remove the target's.
	store := virtualKeyStore(t, "removed-key", "live-key")
	p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"removed-key", "live-key"} {
		labels := getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{"virtual_key_id": id})
		p.UpstreamRequestsTotal.WithLabelValues(labels...).Inc()
	}

	bodies := make(chan []byte, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(zr)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		bodies <- body
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = p.Cleanup() })
	if err := p.EnablePushGateway(&PushGatewayConfig{
		PushGatewayURL: schemas.NewSecretVar(srv.URL),
		PushInterval:   3600,
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case body := <-bodies:
		if !bytes.Contains(body, []byte("removed-key")) {
			t.Fatal("initial push is missing the key to be removed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("push gateway received no initial payload")
	}
	// Stage the id without waking the worker, so nothing but Cleanup's drain takes it.
	p.virtualKeyDeleteMu.Lock()
	p.virtualKeyDeletePending = append(p.virtualKeyDeletePending, "removed-key")
	p.virtualKeyDeleteMu.Unlock()
	if err := p.Cleanup(); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-bodies:
		if bytes.Contains(body, []byte("removed-key")) || !bytes.Contains(body, []byte("live-key")) {
			t.Fatal("final push should contain the live key only")
		}
	default:
		t.Fatal("push gateway received no final payload")
	}
}

// The push URL must be the one client_golang's pusher builds, which the gateway decodes.
func TestPushGatewayURLMatchesClientGolang(t *testing.T) {
	paths := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.EscapedPath()
	}))
	defer srv.Close()
	cases := []struct{ job, instance string }{
		{"bifrost", "host-1"},
		{"team/gateway", "host-1"},
		{"bifrost", "eu/west/1"},
		{"bifrost", ""},
		{"job name+1", "host?a=b&c"},
	}
	for _, tc := range cases {
		if err := push.New(srv.URL+"/", tc.job).Grouping("instance", tc.instance).Push(); err != nil {
			t.Fatalf("client_golang push for %+v: %v", tc, err)
		}
		want := srv.URL + <-paths
		if got := pushGatewayURL(srv.URL+"/", tc.job, tc.instance); got != want {
			t.Errorf("pushGatewayURL(%q, %q) = %q, client_golang pushes to %q", tc.job, tc.instance, got, want)
		}
	}
	if got := pushGatewayURL("pushgateway:9091", "bifrost", "h"); got != "http://pushgateway:9091/metrics/job/bifrost/instance/h" {
		t.Errorf("a URL without a scheme became %q, want http:// added", got)
	}
}

// A gateway that stops answering must not hold a push forever: the push ends when its context
// is cancelled (DisablePushGateway, shutdown) or its deadline passes, and leaves nothing running.
func TestPushGatewayPushEndsWhenTheGatewayHangs(t *testing.T) {
	p := newTestPlugin(t)
	for i := range 2000 { // more than the connection buffers, so the encoder is mid-write
		p.ObserveWarmupRoutingEmbedding("openai", "model-"+strconv.Itoa(i), 0)
	}
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-release // never reads the body, never answers
	}))
	defer srv.Close()
	idle := runtime.NumGoroutine()

	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- p.push(ctx, &pushTarget{url: srv.URL + "/metrics/job/bifrost", timeout: time.Minute}) }()
		<-arrived
		cancel()
		select {
		case err := <-done:
			if err == nil {
				t.Error("push to a hung gateway reported success")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("push did not return after its context was cancelled")
		}
	})
	t.Run("deadline", func(t *testing.T) {
		start := time.Now()
		err := p.push(context.Background(), &pushTarget{url: srv.URL + "/metrics/job/bifrost", timeout: 100 * time.Millisecond})
		if err == nil {
			t.Error("push to a hung gateway reported success")
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("push took %v, want it to stop at its 100ms deadline", took)
		}
	})
	close(release) // the handlers are goroutines too
	http.DefaultClient.CloseIdleConnections()
	srv.CloseClientConnections()
	for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > idle; {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines = %d, want %d: a push left its encoder running", runtime.NumGoroutine(), idle)
		}
		time.Sleep(time.Millisecond)
	}
}

// A push the gateway rejects is an error carrying the gateway's answer.
func TestPushGatewayPushReportsARejectedPush(t *testing.T) {
	p := newTestPlugin(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "pushed metrics are invalid", http.StatusBadRequest)
	}))
	defer srv.Close()
	err := p.push(context.Background(), &pushTarget{url: srv.URL + "/metrics/job/bifrost", timeout: time.Minute})
	if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "pushed metrics are invalid") {
		t.Errorf("push error = %v, want the 400 and the gateway's message", err)
	}
}

// A gateway URL that answers 307 or 308 is followed with the whole payload sent again, for the
// plugin's own registry and for a supplied one. A redirect that never ends is an error.
func TestPushGatewayPushFollowsMethodPreservingRedirects(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	for _, supplied := range []bool{false, true} {
		for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			t.Run(fmt.Sprintf("supplied registry %v, %d", supplied, code), func(t *testing.T) {
				cfg := &Config{}
				if supplied {
					cfg.Registry = prometheus.NewRegistry()
				}
				p, err := Init(cfg, nil, logger)
				if err != nil {
					t.Fatalf("Init: %v", err)
				}
				for i := range 2*scrapeBatch + 7 {
					p.ObserveWarmupRoutingEmbedding("openai", "model-"+strconv.Itoa(i), 0)
				}
				type pushed struct {
					method, path string
					body         []byte
				}
				pushes := make(chan pushed, 1)
				final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					pushes <- pushed{r.Method, r.URL.Path, body}
				}))
				defer final.Close()
				front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, final.URL+r.URL.Path, code)
				}))
				defer front.Close()
				if err := p.push(context.Background(), &pushTarget{url: front.URL + "/metrics/job/bifrost", timeout: time.Minute}); err != nil {
					t.Fatalf("push: %v", err)
				}
				got := <-pushes
				if got.method != http.MethodPut || got.path != "/metrics/job/bifrost" {
					t.Errorf("redirected request = %s %s, want PUT /metrics/job/bifrost", got.method, got.path)
				}
				_, lines := scrapeShape(gunzip(t, got.body))
				series := 0
				for _, line := range lines {
					if strings.HasPrefix(line, "bifrost_routing_embedding_requests_total{") {
						series++
					}
				}
				if want := 2*scrapeBatch + 7; series != want {
					t.Errorf("redirected push carries %d routing embedding series, want %d", series, want)
				}
			})
		}
	}

	p := newTestPlugin(t)
	var loop *httptest.Server
	loop = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, loop.URL+r.URL.Path, http.StatusPermanentRedirect)
	}))
	defer loop.Close()
	if err := p.push(context.Background(), &pushTarget{url: loop.URL + "/metrics/job/bifrost", timeout: time.Minute}); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Errorf("push through a redirect loop = %v, want the client's redirect limit", err)
	}
}

func boolPtr(b bool) *bool { return &b }

// TestApplyCustomLabels covers applyCustomLabels' resolution behavior: values
// sourced from x-bf-dim-* dimensions, values from a direct typed context key,
// and dimension precedence when both are present. Header-level exclusion of the
// removed x-bf-prom-* prefix is enforced upstream in the HTTP transport, not here.
func TestApplyCustomLabels(t *testing.T) {
	tests := []struct {
		name         string
		customLabels []string
		dimensions   map[string]string
		typedKeys    map[string]string // set via ctx.SetValue(BifrostContextKey(k), v)
		want         map[string]string
	}{
		{
			name:         "resolves from dimensions",
			customLabels: []string{"environment"},
			dimensions:   map[string]string{"environment": "production"},
			want:         map[string]string{"environment": "production"},
		},
		{
			name:         "resolves from direct typed context key",
			customLabels: []string{"tenant"},
			typedKeys:    map[string]string{"tenant": "acme"},
			want:         map[string]string{"tenant": "acme"},
		},
		{
			name:         "dimension takes precedence over typed key",
			customLabels: []string{"region"},
			dimensions:   map[string]string{"region": "us-east-1"},
			typedKeys:    map[string]string{"region": "eu-west-1"},
			want:         map[string]string{"region": "us-east-1"},
		},
		{
			name:         "label absent from all sources is not emitted",
			customLabels: []string{"missing"},
			want:         map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(time.Minute))
			if tt.dimensions != nil {
				ctx.SetValue(schemas.BifrostContextKeyDimensions, tt.dimensions)
			}
			for k, v := range tt.typedKeys {
				ctx.SetValue(schemas.BifrostContextKey(k), v)
			}

			p := &PrometheusPlugin{customLabels: tt.customLabels}
			got := map[string]string{}
			p.applyCustomLabels(ctx, got)

			if len(got) != len(tt.want) {
				t.Fatalf("label count = %d, want %d (got %v)", len(got), len(tt.want), got)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("label %q = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

// TestSpliceLabelValues pins the final label-value ordering produced for the latency,
// error, and cache-hit metrics: default labels first, then the metric's extra values
// (is_success / status_code+error_type / cache_type), then the custom labels. Metric
// vectors match values to label names purely by position, so any reordering here
// silently attributes values to the wrong labels.
// A custom-dimension header whose value is not valid UTF-8 is recorded with the bad bytes
// replaced, so the HTTP metrics take it and the scrape stays valid.
func TestHTTPMiddlewareReplacesInvalidUTF8InDimensionHeaders(t *testing.T) {
	p, err := Init(&Config{CustomLabels: []string{"env"}}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	var req fasthttp.Request
	req.SetRequestURI("http://bifrost/v1/chat/completions")
	req.Header.SetBytesKV([]byte("x-bf-dim-env"), []byte("bad\xffval"))
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	p.HTTPMiddleware(func(*fasthttp.RequestCtx) {})(&ctx)

	mfs, err := p.registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "http_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "env" && l.GetValue() == "bad\ufffdval" && m.GetCounter().GetValue() == 1 {
					return
				}
			}
		}
	}
	t.Fatal("no http_requests_total series with env=\"bad\ufffdval\"")
}

// BenchmarkDimensionHeaders measures reading a request's labels in the HTTP middleware: with no
// x-bf-dim-* header, with three valid ones, and with one whose value is not valid UTF-8.
func BenchmarkDimensionHeaders(b *testing.B) {
	for _, tc := range []struct {
		name string
		dims map[string]string
	}{
		{"no dimensions", nil},
		{"three valid", map[string]string{"x-bf-dim-env": "production", "x-bf-dim-team": "platform-payments", "x-bf-dim-region": "eu-west-1"}},
		{"one invalid", map[string]string{"x-bf-dim-env": "bad\xffvalue"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var req fasthttp.Request
			req.SetRequestURI("http://bifrost/v1/chat/completions")
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer sk-bf-example")
			for k, v := range tc.dims {
				req.Header.Set(k, v)
			}
			var ctx fasthttp.RequestCtx
			ctx.Init(&req, nil, nil)
			b.ReportAllocs()
			for b.Loop() {
				collectPrometheusKeyValues(&ctx)
			}
		})
	}
}

// BenchmarkTraceMetrics measures recording one A2A operation and one relay call from a finished
// trace, for a label set that already has its series, with the virtual key labels on and off.
func BenchmarkTraceMetrics(b *testing.B) {
	for _, scenario := range []string{"a2a", "relay"} {
		for _, enabled := range []bool{true, false} {
			b.Run(fmt.Sprintf("%s/key labels %v", scenario, enabled), func(b *testing.B) {
				p, err := Init(&Config{VirtualKeyLabelsEnabled: boolPtr(enabled)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
				if err != nil {
					b.Fatalf("Init: %v", err)
				}
				record := p.recordA2AMetrics
				if scenario == "relay" {
					record = p.recordRelayMetrics
				}
				trace := footprintTrace(scenario, 1)
				record(trace)
				b.ReportAllocs()
				for b.Loop() {
					record(trace)
				}
			})
		}
	}
}

// Concurrent requests read the plugin's label names and never write them, with the virtual key
// labels off or on and custom labels configured. Run with -race.
func TestHooksDoNotWriteSharedLabelNames(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		p, err := Init(&Config{CustomLabels: []string{"env", "region"}, VirtualKeyLabelsEnabled: boolPtr(enabled)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		mcpResp := &schemas.BifrostMCPResponse{ExtraFields: schemas.BifrostMCPResponseExtraFields{
			MCPRequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "ctx7", ToolName: "query-docs", Latency: 250,
		}}
		var wg sync.WaitGroup
		for key := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 50 {
					ctx := footprintContext(schemas.ChatCompletionRequest, key)
					if _, _, err := p.PostLLMHook(ctx, footprintResponse(schemas.ChatCompletionRequest, 0), nil); err != nil {
						t.Errorf("PostLLMHook: %v", err)
					}
					if _, _, err := p.PostMCPHook(ctx, mcpResp, nil); err != nil {
						t.Errorf("PostMCPHook: %v", err)
					}
				}
			}()
		}
		wg.Wait()
		waitForCounter(t, p.registry, "bifrost_upstream_requests_total", 400)
		_ = p.Cleanup()
	}
}

// The virtual key labels are on every per-key metric family only when the setting is on. With
// it off, the default, requests by different keys land on the same series.
func TestVirtualKeyLabelsFollowTheSetting(t *testing.T) {
	families := []string{
		"bifrost_upstream_requests_total", "bifrost_upstream_latency_seconds",
		"bifrost_mcp_client_operation_duration_seconds", "bifrost_a2a_client_operation_duration_seconds",
		"bifrost_relay_operation_duration_seconds", "bifrost_relay_cost_total",
	}
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%v", enabled), func(t *testing.T) {
			cfg := &Config{CustomLabels: []string{"virtual_key_id", "region"}}
			if enabled {
				cfg.VirtualKeyLabelsEnabled = boolPtr(true)
			}
			p, err := Init(cfg, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			defer p.Cleanup()
			mcpResp := &schemas.BifrostMCPResponse{ExtraFields: schemas.BifrostMCPResponseExtraFields{
				MCPRequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "ctx7", ToolName: "query-docs", Latency: 250,
			}}
			for key := range 2 {
				ctx := footprintContext(schemas.ChatCompletionRequest, key)
				// A dimension named like the label must not bring it back as a custom label.
				ctx.SetValue(schemas.BifrostContextKeyDimensions, map[string]string{"virtual_key_id": "from-header", "region": "eu"})
				if _, _, err := p.PostLLMHook(ctx, footprintResponse(schemas.ChatCompletionRequest, 0), nil); err != nil {
					t.Fatalf("PostLLMHook: %v", err)
				}
				if _, _, err := p.PostMCPHook(ctx, mcpResp, nil); err != nil {
					t.Fatalf("PostMCPHook: %v", err)
				}
				for _, scenario := range []string{"a2a", "relay"} {
					if err := p.Inject(context.Background(), footprintTrace(scenario, key)); err != nil {
						t.Fatalf("Inject %s: %v", scenario, err)
					}
				}
			}
			waitForCounter(t, p.registry, "bifrost_upstream_requests_total", 2)
			waitForSamples(t, p, "bifrost_upstream_latency_seconds", 2)

			mfs, err := p.registry.Gather()
			if err != nil {
				t.Fatalf("Gather: %v", err)
			}
			wantSeries := 1
			if enabled {
				wantSeries = 2
			}
			keyIDs := []string{fmt.Sprintf("%s%012d", footprintKeyPrefix, 0), fmt.Sprintf("%s%012d", footprintKeyPrefix, 1)}
			seen := map[string]int{}
			for _, mf := range mfs {
				if !slices.Contains(families, mf.GetName()) {
					continue
				}
				seen[mf.GetName()] = len(mf.GetMetric())
				for i, m := range mf.GetMetric() {
					labels := map[string]string{}
					for _, l := range m.GetLabel() {
						labels[l.GetName()] = l.GetValue()
					}
					id, hasID := labels["virtual_key_id"]
					_, hasName := labels["virtual_key_name"]
					if hasID != enabled || hasName != enabled {
						t.Errorf("%s series %d: virtual_key_id present=%v virtual_key_name present=%v, want both %v", mf.GetName(), i, hasID, hasName, enabled)
					}
					if enabled && !slices.Contains(keyIDs, id) {
						t.Errorf("%s series %d: virtual_key_id = %q, want one of %v", mf.GetName(), i, id, keyIDs)
					}
					if labels["team_name"] != "engineering" {
						t.Errorf("%s series %d: team_name = %q, want engineering", mf.GetName(), i, labels["team_name"])
					}
				}
			}
			for _, name := range families {
				if seen[name] != wantSeries {
					t.Errorf("%s has %d series for two keys, want %d", name, seen[name], wantSeries)
				}
			}
		})
	}
}

func TestSpliceLabelValues(t *testing.T) {
	defaults := []string{"openai", "gpt-4o", "chat"} // provider, model, method
	custom := []string{"team-a", "env-prod"}         // custom dimension labels
	base := append(append([]string{}, defaults...), custom...)

	tests := []struct {
		name   string
		in     []string
		extras []string
		want   []string
	}{
		{
			name:   "latency is_success between defaults and custom labels",
			in:     base,
			extras: []string{"true"},
			want:   []string{"openai", "gpt-4o", "chat", "true", "team-a", "env-prod"},
		},
		{
			name:   "error status_code and error_type keep their order",
			in:     base,
			extras: []string{"429", "rate_limit"},
			want:   []string{"openai", "gpt-4o", "chat", "429", "rate_limit", "team-a", "env-prod"},
		},
		{
			name:   "cache_type between defaults and custom labels",
			in:     base,
			extras: []string{"semantic"},
			want:   []string{"openai", "gpt-4o", "chat", "semantic", "team-a", "env-prod"},
		},
		{
			name:   "no custom labels appends extras at the end",
			in:     defaults,
			extras: []string{"true"},
			want:   []string{"openai", "gpt-4o", "chat", "true"},
		},
		{
			name:   "no extras returns the input unchanged",
			in:     base,
			extras: nil,
			want:   []string{"openai", "gpt-4o", "chat", "team-a", "env-prod"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := slices.Clone(tt.in)
			got := spliceLabelValues(tt.in, len(defaults), tt.extras...)
			if !slices.Equal(got, tt.want) {
				t.Errorf("spliceLabelValues() = %v, want %v", got, tt.want)
			}
			if !slices.Equal(tt.in, before) {
				t.Errorf("input mutated: %v, was %v", tt.in, before)
			}
		})
	}
}

// gaugeValue gathers the named gauge family and returns the value of the single series whose
// labels all match, and whether such a series exists at all (a key the plugin never touched
// has no series, which is the "unchanged" the docs promise for model failures).
func gaugeValue(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range fams {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := 0
			for _, lp := range m.GetLabel() {
				if want, ok := labels[lp.GetName()]; ok && lp.GetValue() == want {
					matched++
				}
			}
			if matched == len(labels) {
				return m.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

// TestProviderKeyUpSkipsModelAndRegionFailures pins the bifrost_provider_key_up contract the
// docs describe: a failed attempt marks its key 0, except when the failure says nothing about
// the key's health: a model this key cannot reach or that was retired (model_access,
// model_gone), or a region block that may be the gateway's location (region_blocked). Those
// leave the key's gauge untouched. A caller's cancellation carries no fail_reason, since the caller
// leaving says nothing about the key, so it leaves the gauge untouched too; a timeout carries one and
// marks the key down. The key that finally served is marked 1 either way.
func TestProviderKeyUpSkipsModelAndRegionFailures(t *testing.T) {
	cases := []struct {
		name       string
		class      schemas.FailureClass
		failReason string
		status     int
		wantSeries bool
	}{
		{"credential failure marks the key down", schemas.FailureClassCredential, "authentication_error", 401, true},
		{"rate limit marks the key down", schemas.FailureClassRateLimit, "rate_limit_error", 429, true},
		{"model_access leaves the key untouched", schemas.FailureClassModelAccess, "model_access_error", 404, false},
		{"model_gone leaves the key untouched", schemas.FailureClassModelGone, "model_retired_error", 404, false},
		{"region_blocked leaves the key untouched", schemas.FailureClassRegionBlocked, "region_blocked_error", 400, false},
		{"timeout marks the key down", schemas.FailureClassTimeout, schemas.RequestTimedOut, 504, true},
		{"a cancellation, with no fail_reason, leaves the key untouched", schemas.FailureClassCancelled, "", 499, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t)
			resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
				Usage: &schemas.BifrostLLMUsage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2},
			}}
			resp.PopulateExtraFields(schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4o", "gpt-4o")

			status := tc.status
			var failReason *string
			if tc.failReason != "" {
				failReason = &tc.failReason
			}
			ctx := newHookContext(schemas.ChatCompletionRequest)
			ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "key-b")
			ctx.SetValue(schemas.BifrostContextKeySelectedKeyName, "Key B")
			ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, 1)
			ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{
				{Attempt: 0, KeyID: "key-a", KeyName: "Key A", FailReason: failReason, FailureClass: tc.class, StatusCode: &status, TriggeredRotation: true},
				{Attempt: 1, KeyID: "key-b", KeyName: "Key B"},
			})
			if _, _, err := p.PostLLMHook(ctx, resp, nil); err != nil {
				t.Fatalf("PostLLMHook: %v", err)
			}
			// The key-health writes precede this counter in the same goroutine.
			waitForCounter(t, p.registry, "bifrost_upstream_requests_total", 1)

			got, ok := gaugeValue(t, p.registry, "bifrost_provider_key_up", map[string]string{"provider": "openai", "key_id": "key-a", "key_name": "Key A"})
			if tc.wantSeries && (!ok || got != 0) {
				t.Errorf("key-a gauge present=%v value=%v after %s failure, want 0", ok, got, tc.class)
			}
			if !tc.wantSeries && ok {
				t.Errorf("key-a gauge set to %v after %s failure, want untouched (no series): that failure says nothing about the key's health", got, tc.class)
			}
			if got, ok := gaugeValue(t, p.registry, "bifrost_provider_key_up", map[string]string{"provider": "openai", "key_id": "key-b", "key_name": "Key B"}); !ok || got != 1 {
				t.Errorf("key-b gauge present=%v value=%v, want 1 for the key that served", ok, got)
			}
		})
	}
}

// Metrics built their label sets by appending to one shared slice, so a spliced name
// (is_success etc.) got overwritten by a custom label and Gather failed with a
// duplicate. Needs both user_labels_enabled and custom labels to reproduce.
func TestLabelSetsAreNotAliased(t *testing.T) {
	log := bifrost.NewDefaultLogger(schemas.LogLevelError)
	for _, tc := range []struct {
		name       string
		userLabels bool
		custom     []string
	}{
		{"both on", true, []string{"user-email"}},
		{"custom only", false, []string{"user-email"}},
		{"user labels only", true, nil},
		{"neither", false, nil},
		{"several custom", true, []string{"user-email", "tenant", "region"}},
		{"many custom", true, manyLabels(50)},
		// A custom label naming one of the per-metric labels used to duplicate it on that
		// metric and panic during registration, which took the gateway down at boot.
		{"collides with spliced label", true, []string{"is_success"}},
		{"collides with error metric labels", false, []string{"status_code", "error_type"}},
		{"collides with cache label", false, []string{"cache_type"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{CustomLabels: tc.custom}
			if tc.userLabels {
				cfg.UserLabelsEnabled = boolPtr(true)
			}
			p, err := Init(cfg, nil, log)
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			defer p.Cleanup()

			// The spliced metric is the one that aliased; assert its set directly.
			want := append(append([]string{}, p.defaultBifrostLabels...), "is_success")
			want = append(want, p.customLabels...)
			seen := map[string]bool{}
			for _, l := range want {
				if seen[l] {
					t.Errorf("duplicate label %q in set of %d", l, len(want))
				}
				seen[l] = true
			}

			p.UpstreamLatencySeconds.WithLabelValues(make([]string, len(want))...).Observe(1)
			if _, err := p.GetMetricsGatherer().Gather(); err != nil {
				t.Fatalf("Gather failed (/metrics would 500): %v", err)
			}
		})
	}
}

func manyLabels(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "custom_" + strconv.Itoa(i)
	}
	return out
}

// Init registers every metric through promauto, which panics rather than returning an
// error. At boot that killed the process over a stored config value, so Init recovers and
// reports the failure instead.
func TestInitReturnsErrorOnRegistrationConflict(t *testing.T) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "http_requests_total", Help: "conflicting registration"},
		[]string{"path", "method", "status"},
	))

	p, err := Init(&Config{Registry: registry}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err == nil {
		t.Fatal("Init succeeded despite a conflicting metric registration; a panic here takes the gateway down at boot")
	}
	if p != nil {
		t.Fatalf("Init returned a plugin alongside the error: %v", p)
	}
}

// overheadResponse is a minimal chat response PostLLMHook accepts as a completed request.
func overheadResponse() *schemas.BifrostResponse {
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	resp.PopulateExtraFields(schemas.ChatCompletionRequest, "openai", "m", "m")
	return resp
}

// waitForOverheadSeries polls until bifrost_overhead_latency_microseconds has want series.
func waitForOverheadSeries(t *testing.T, p *PrometheusPlugin, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := testutil.CollectAndCount(p.OverheadLatencyMicros)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("bifrost_overhead_latency_microseconds series = %d, want %d (timed out)", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The HTTP server runs transport hooks on one BifrostContext and LLM hooks on a separate
// handler context seeded from it; values set on the handler context never flow back. The
// scalar overhead histogram was never observed over HTTP because of that split.
func TestOverheadLatencyRecordedAcrossTransportAndHandlerContexts(t *testing.T) {
	p := newTestPlugin(t)
	transportCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if _, err := p.HTTPTransportPreHook(transportCtx, &schemas.HTTPRequest{}); err != nil {
		t.Fatalf("HTTPTransportPreHook: %v", err)
	}
	// Mirrors TransportInterceptorMiddleware -> fasthttp user values -> ConvertToBifrostContext.
	handlerCtx := schemas.NewBifrostContext(context.Background(), time.Now().Add(time.Minute))
	for k, v := range transportCtx.GetUserValues() {
		handlerCtx.SetValue(k, v)
	}
	handlerCtx.ResetUpstreamLatency()
	if _, _, err := p.PreLLMHook(handlerCtx, &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest}); err != nil {
		t.Fatalf("PreLLMHook: %v", err)
	}
	schemas.AddUpstreamLatency(handlerCtx, time.Millisecond)
	if _, _, err := p.PostLLMHook(handlerCtx, overheadResponse(), nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	if err := p.HTTPTransportPostHook(transportCtx, &schemas.HTTPRequest{}, &schemas.HTTPResponse{}); err != nil {
		t.Fatalf("HTTPTransportPostHook: %v", err)
	}
	if got := testutil.CollectAndCount(p.OverheadLatencyMicros); got != 1 {
		t.Fatalf("bifrost_overhead_latency_microseconds series = %d, want 1", got)
	}
	// The LLM-hook goroutine must not record a second observation for an HTTP request.
	time.Sleep(50 * time.Millisecond)
	if got := histogramSampleCount(t, p.registry, "bifrost_overhead_latency_microseconds"); got != 1 {
		t.Fatalf("bifrost_overhead_latency_microseconds samples = %d, want 1", got)
	}
}

// runHTTPRequest drives one request through the plugin the way the HTTP server does: transport
// hooks on one context, LLM hooks on a separate handler context seeded from it. The LLM hooks get
// a plugin-scoped context that is released when they return, as the real pipeline does.
func runHTTPRequest(t *testing.T, p *PrometheusPlugin, reqType schemas.RequestType, transportAge, upstream time.Duration, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	t.Helper()
	transportCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if _, err := p.HTTPTransportPreHook(transportCtx, &schemas.HTTPRequest{}); err != nil {
		t.Fatalf("HTTPTransportPreHook: %v", err)
	}
	slot := transportCtx.Value(overheadSlotKey).(*overheadSlot)
	slot.start = time.Now().Add(-transportAge)
	handlerCtx := schemas.NewBifrostContext(context.Background(), time.Now().Add(time.Minute))
	for k, v := range transportCtx.GetUserValues() {
		handlerCtx.SetValue(k, v)
	}
	handlerCtx.ResetUpstreamLatency()
	name := PluginName
	pre := handlerCtx.WithPluginScope(&name)
	if _, _, err := p.PreLLMHook(pre, &schemas.BifrostRequest{RequestType: reqType}); err != nil {
		t.Fatalf("PreLLMHook: %v", err)
	}
	pre.ReleasePluginScope()
	schemas.AddUpstreamLatency(handlerCtx, upstream)
	post := handlerCtx.WithPluginScope(&name)
	if _, _, err := p.PostLLMHook(post, result, bifrostErr); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	post.ReleasePluginScope()
	if err := p.HTTPTransportPostHook(transportCtx, &schemas.HTTPRequest{}, &schemas.HTTPResponse{}); err != nil {
		t.Fatalf("HTTPTransportPostHook: %v", err)
	}
}

// histogramSum sums the observed values across every series of a histogram family.
func histogramSum(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var sum float64
	for _, mf := range fams {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			sum += m.GetHistogram().GetSampleSum()
		}
	}
	return sum
}

// The observed value is the transport window minus upstream: 50ms - 20ms is ~30ms.
func TestOverheadLatencyValueIsTransportWindowMinusUpstream(t *testing.T) {
	p := newTestPlugin(t)
	runHTTPRequest(t, p, schemas.ChatCompletionRequest, 50*time.Millisecond, 20*time.Millisecond, overheadResponse(), nil)
	if got := histogramSampleCount(t, p.registry, "bifrost_overhead_latency_microseconds"); got != 1 {
		t.Fatalf("samples = %d, want 1", got)
	}
	if got := histogramSum(t, p.registry, "bifrost_overhead_latency_microseconds"); got < 30000 || got >= 45000 {
		t.Fatalf("overhead = %vus, want ~30000us (50ms window minus 20ms upstream)", got)
	}
}

// Upstream longer than the transport window clamps to zero rather than going negative.
func TestOverheadLatencyClampsAtZero(t *testing.T) {
	p := newTestPlugin(t)
	runHTTPRequest(t, p, schemas.ChatCompletionRequest, 10*time.Millisecond, 100*time.Millisecond, overheadResponse(), nil)
	if got := histogramSampleCount(t, p.registry, "bifrost_overhead_latency_microseconds"); got != 1 {
		t.Fatalf("samples = %d, want 1", got)
	}
	if got := histogramSum(t, p.registry, "bifrost_overhead_latency_microseconds"); got != 0 {
		t.Fatalf("overhead = %vus, want 0 (clamped)", got)
	}
}

// A plugin short-circuit rejecting a stream request runs post hooks with an error and no
// stream-end indicator. That still ends the request, so its overhead is recorded.
func TestOverheadLatencyRecordedForStreamShortCircuitError(t *testing.T) {
	p := newTestPlugin(t)
	runHTTPRequest(t, p, schemas.ResponsesStreamRequest, 10*time.Millisecond, 0, nil, streamError(schemas.ResponsesStreamRequest, 429))
	if got := histogramSampleCount(t, p.registry, "bifrost_overhead_latency_microseconds"); got != 1 {
		t.Fatalf("samples = %d, want 1: a rejected stream request recorded no overhead", got)
	}
}

// Go SDK callers have no transport hooks, so PostLLMHook records overhead itself.
func TestOverheadLatencyRecordedForSDKCaller(t *testing.T) {
	p := newTestPlugin(t)
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(time.Minute))
	ctx.ResetUpstreamLatency()
	if _, _, err := p.PreLLMHook(ctx, &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest}); err != nil {
		t.Fatalf("PreLLMHook: %v", err)
	}
	if _, _, err := p.PostLLMHook(ctx, overheadResponse(), nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	waitForOverheadSeries(t, p, 1)
}

// histogramSampleCount sums the observation count across every series of a histogram family.
func histogramSampleCount(t *testing.T, reg *prometheus.Registry, name string) uint64 {
	t.Helper()
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var n uint64
	for _, mf := range fams {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			n += m.GetHistogram().GetSampleCount()
		}
	}
	return n
}

// runAttempt drives one attempt through the hooks the way core does: reset the request's
// accumulator once, mark the attempt, run PreLLMHook, let the test shape what the attempt
// did (provider time, queue wait, delays inside the hook window), then run PostLLMHook.
func runAttempt(t *testing.T, p *PrometheusPlugin, ctx *schemas.BifrostContext, reqType schemas.RequestType, during func(), result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	t.Helper()
	ctx.MarkAttemptStart()
	if _, _, err := p.PreLLMHook(ctx, &schemas.BifrostRequest{RequestType: reqType}); err != nil {
		t.Fatalf("PreLLMHook: %v", err)
	}
	if during != nil {
		during()
	}
	if _, _, err := p.PostLLMHook(ctx, result, bifrostErr); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
}

// waitForSamples polls until the histogram family has want observations.
func waitForSamples(t *testing.T, p *PrometheusPlugin, name string, want uint64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if got := histogramSampleCount(t, p.registry, name); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s samples = %d, want %d (timed out)", name, histogramSampleCount(t, p.registry, name), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// settle waits for the metric goroutine of everything already run, using a counter the
// goroutine records unconditionally, then lets any other observation land.
func settle(t *testing.T, p *PrometheusPlugin, attempts uint64) {
	t.Helper()
	waitForSamples(t, p, "bifrost_request_retries", attempts)
}

// The point of the change: time spent in the hook window outside the provider call, a slow
// plugin hook or a retry backoff sleep, is not upstream latency. The observation is the
// socket time the attempt accumulated, whatever the wall clock between the hooks read.
func TestUpstreamLatencyIsProviderTimeOnly(t *testing.T) {
	p := newTestPlugin(t)
	ctx := newHookContext(schemas.ChatCompletionRequest)
	ctx.ResetUpstreamLatency()
	runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() {
		time.Sleep(60 * time.Millisecond)
		schemas.AddUpstreamLatency(ctx, 25*time.Millisecond)
	}, overheadResponse(), nil)
	settle(t, p, 1)

	if got := histogramSampleCount(t, p.registry, "bifrost_upstream_latency_seconds"); got != 1 {
		t.Fatalf("samples = %d, want 1", got)
	}
	if got := histogramSum(t, p.registry, "bifrost_upstream_latency_seconds"); got != 0.025 {
		t.Fatalf("upstream latency = %vs, want 0.025s: the 60ms of hook-window time outside the provider call leaked in", got)
	}
}

// A retried attempt sums its calls, because the accumulator adds every socket wait and a
// retry is the same attempt. Backoff between them is not counted.
func TestUpstreamLatencySumsRetriesInsideOneAttempt(t *testing.T) {
	p := newTestPlugin(t)
	ctx := newHookContext(schemas.ChatCompletionRequest)
	ctx.ResetUpstreamLatency()
	runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() {
		schemas.AddUpstreamLatency(ctx, 100*time.Millisecond)
		time.Sleep(30 * time.Millisecond)
		schemas.AddUpstreamLatency(ctx, 100*time.Millisecond)
	}, overheadResponse(), nil)
	settle(t, p, 1)

	if got := histogramSum(t, p.registry, "bifrost_upstream_latency_seconds"); got != 0.2 {
		t.Fatalf("upstream latency = %vs, want 0.2s (two calls, no backoff)", got)
	}
}

// A fallback runs PostLLMHook once per attempt on one shared accumulator. Each observation
// must be its own attempt's share, so the primary's time is not counted again under the fallback.
func TestUpstreamLatencyIsPerFallbackAttempt(t *testing.T) {
	p := newTestPlugin(t)
	ctx := newHookContext(schemas.ChatCompletionRequest)
	ctx.ResetUpstreamLatency()

	primaryErr := streamError(schemas.ChatCompletionRequest, 500)
	runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() {
		schemas.AddUpstreamLatency(ctx, 80*time.Millisecond)
	}, nil, primaryErr)
	settle(t, p, 1)
	runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() {
		schemas.AddUpstreamLatency(ctx, 30*time.Millisecond)
	}, overheadResponse(), nil)
	settle(t, p, 2)

	if got := histogramSampleCount(t, p.registry, "bifrost_upstream_latency_seconds"); got != 2 {
		t.Fatalf("samples = %d, want 2 (one per attempt)", got)
	}
	if got := histogramSum(t, p.registry, "bifrost_upstream_latency_seconds"); got < 0.1099 || got > 0.1101 {
		t.Fatalf("upstream latency sum = %vs, want 0.110s: 0.080 primary + 0.030 fallback, not 0.080 + 0.110", got)
	}
}

// An attempt that never blocks on a provider socket has no provider latency. Observing a zero
// would put a cache hit or a rejected request into the lowest bucket and drag every quantile down.
func TestUpstreamLatencyNotObservedWithoutProviderCall(t *testing.T) {
	p := newTestPlugin(t)
	ctx := newHookContext(schemas.ChatCompletionRequest)
	ctx.ResetUpstreamLatency()
	runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() { time.Sleep(20 * time.Millisecond) }, overheadResponse(), nil)
	settle(t, p, 1)

	if got := histogramSampleCount(t, p.registry, "bifrost_upstream_latency_seconds"); got != 0 {
		t.Fatalf("samples = %d, want 0 for an attempt that made no provider call", got)
	}
	if got := histogramSampleCount(t, p.registry, "bifrost_provider_queue_wait_seconds"); got != 0 {
		t.Fatalf("queue wait samples = %d, want 0 for an attempt that never reached a worker", got)
	}
}

// WebSocket and realtime turns run the LLM hooks without core opening an attempt window, and they
// skip the provider queue, so they keep the pre-hook to post-hook duration they always reported.
func TestNoAttemptWindowReportsHookWindow(t *testing.T) {
	p := newTestPlugin(t)
	ctx := newHookContext(schemas.ChatCompletionRequest)
	ctx.ResetUpstreamLatency()
	schemas.AddUpstreamLatency(ctx, 50*time.Millisecond)
	if _, _, err := p.PreLLMHook(ctx, &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest}); err != nil {
		t.Fatalf("PreLLMHook: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, _, err := p.PostLLMHook(ctx, overheadResponse(), nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	settle(t, p, 1)

	if got := histogramSampleCount(t, p.registry, "bifrost_upstream_latency_seconds"); got != 1 {
		t.Fatalf("upstream samples = %d, want 1", got)
	}
	if got := histogramSum(t, p.registry, "bifrost_upstream_latency_seconds"); got < 0.02 || got >= 0.05 {
		t.Fatalf("upstream latency = %vs, want the ~20ms hook window, not the 50ms accumulated before the hooks", got)
	}
}

// A failed attempt still blocked on the provider, so its time lands in the is_success=false series.
func TestUpstreamLatencyLabelsFailure(t *testing.T) {
	p := newTestPlugin(t)
	ctx := newHookContext(schemas.ChatCompletionRequest)
	ctx.ResetUpstreamLatency()
	runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() {
		schemas.AddUpstreamLatency(ctx, 15*time.Millisecond)
	}, nil, streamError(schemas.ChatCompletionRequest, 500))
	settle(t, p, 1)

	fams, err := p.registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range fams {
		if mf.GetName() != "bifrost_upstream_latency_seconds" {
			continue
		}
		if len(mf.GetMetric()) != 1 {
			t.Fatalf("series = %d, want 1", len(mf.GetMetric()))
		}
		for _, l := range mf.GetMetric()[0].GetLabel() {
			if l.GetName() == "is_success" && l.GetValue() != "false" {
				t.Fatalf("is_success = %q, want false", l.GetValue())
			}
		}
		return
	}
	t.Fatal("bifrost_upstream_latency_seconds not exported")
}

// A request's series say which model router took it, by id and name, and carry no label for a
// routing rule: model routers are what route a request.
func TestMetricsLabelTheModelRouter(t *testing.T) {
	p := newTestPlugin(t)
	ctx := newHookContext(schemas.ChatCompletionRequest)
	ctx.SetValue(schemas.BifrostContextKeyModelRouterID, "premium")
	ctx.SetValue(schemas.BifrostContextKeyModelRouterName, "Premium tier")
	ctx.ResetUpstreamLatency()
	runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() {
		schemas.AddUpstreamLatency(ctx, 15*time.Millisecond)
	}, overheadResponse(), nil)
	settle(t, p, 1)

	fams, err := p.registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range fams {
		if mf.GetName() != "bifrost_upstream_latency_seconds" {
			continue
		}
		if len(mf.GetMetric()) != 1 {
			t.Fatalf("series = %d, want 1", len(mf.GetMetric()))
		}
		labels := map[string]string{}
		for _, l := range mf.GetMetric()[0].GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		if labels["model_router_id"] != "premium" || labels["model_router_name"] != "Premium tier" {
			t.Fatalf("model router labels = %q %q, want premium / Premium tier", labels["model_router_id"], labels["model_router_name"])
		}
		// New series carry the router only; the routing rule labels stay on series from before.
		for name := range labels {
			if strings.Contains(name, "routing_rule") {
				t.Fatalf("series carries the label %q", name)
			}
		}
		return
	}
	t.Fatal("bifrost_upstream_latency_seconds not exported")
}

// A stream records the provider time of the attempt that answered, once, on its final chunk.
// Intermediate chunks record nothing, and the socket time that keeps accumulating while the
// stream drains is part of the final read.
func TestStreamUpstreamLatencyObservedOnFinalChunkOnly(t *testing.T) {
	p := newTestPlugin(t)
	ctx := newHookContext(schemas.ChatCompletionStreamRequest)
	ctx.ResetUpstreamLatency()
	ctx.MarkAttemptStart()
	if _, _, err := p.PreLLMHook(ctx, &schemas.BifrostRequest{RequestType: schemas.ChatCompletionStreamRequest}); err != nil {
		t.Fatalf("PreLLMHook: %v", err)
	}
	chunk := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	chunk.PopulateExtraFields(schemas.ChatCompletionStreamRequest, "openai", "m", "m")

	for range 3 {
		schemas.AddUpstreamLatency(ctx, 20*time.Millisecond)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
		if _, _, err := p.PostLLMHook(ctx, chunk, nil); err != nil {
			t.Fatalf("PostLLMHook: %v", err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if got := histogramSampleCount(t, p.registry, "bifrost_upstream_latency_seconds"); got != 0 {
		t.Fatalf("samples = %d after intermediate chunks, want 0", got)
	}

	schemas.AddUpstreamLatency(ctx, 20*time.Millisecond)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	if _, _, err := p.PostLLMHook(ctx, chunk, nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	waitForSamples(t, p, "bifrost_upstream_latency_seconds", 1)
	if got := histogramSum(t, p.registry, "bifrost_upstream_latency_seconds"); got < 0.0799 || got > 0.0801 {
		t.Fatalf("stream upstream latency = %vs, want 0.080s (the whole stream's socket time)", got)
	}
}

// Queue wait is its own series: it is observed from what the worker recorded, and it never
// reaches the upstream latency histogram.
func TestQueueWaitHistogramObservesRecordedWait(t *testing.T) {
	p := newTestPlugin(t)
	ctx := newHookContext(schemas.ChatCompletionRequest)
	ctx.ResetUpstreamLatency()
	runAttempt(t, p, ctx, schemas.ChatCompletionRequest, func() {
		schemas.RecordQueueWait(ctx, 2*time.Second)
		schemas.AddUpstreamLatency(ctx, 40*time.Millisecond)
	}, overheadResponse(), nil)
	settle(t, p, 1)

	waitForSamples(t, p, "bifrost_provider_queue_wait_seconds", 1)
	if got := histogramSum(t, p.registry, "bifrost_provider_queue_wait_seconds"); got != 2 {
		t.Fatalf("queue wait = %vs, want 2s", got)
	}
	if got := histogramSum(t, p.registry, "bifrost_upstream_latency_seconds"); got != 0.04 {
		t.Fatalf("upstream latency = %vs, want 0.04s: a saturated queue must not move it", got)
	}
}

// BenchmarkTransportOverheadHooks covers the per-request transport work: slot stamp,
// active-request slot, LLM-hook capture handoff, and the scalar overhead observation. It runs with
// the virtual key labels off, and on with a store holding the key, from one goroutine and from
// GOMAXPROCS of them.
func BenchmarkTransportOverheadHooks(b *testing.B) {
	run := func(b *testing.B, p *PrometheusPlugin, labels []string, parallel bool) {
		root := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		root.ResetUpstreamLatency()
		req := &schemas.HTTPRequest{}
		resp := &schemas.HTTPResponse{}
		request := func() {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, _ = p.HTTPTransportPreHook(ctx, req)
			p.acquireActiveRequest(ctx, schemas.ResponsesStreamRequest)
			slot := ctx.Value(overheadSlotKey).(*overheadSlot)
			slot.capture.Store(&overheadCapture{labels: labels, root: root})
			_ = p.HTTPTransportPostHook(ctx, req, resp)
		}
		b.ReportAllocs()
		if parallel {
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					request()
				}
			})
			return
		}
		for b.Loop() {
			request()
		}
	}
	for _, parallel := range []bool{false, true} {
		b.Run(fmt.Sprintf("labels=off/parallel=%v", parallel), func(b *testing.B) {
			p, err := Init(&Config{}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
			if err != nil {
				b.Fatalf("Init: %v", err)
			}
			run(b, p, make([]string, len(p.defaultBifrostLabels)), parallel)
		})
		b.Run(fmt.Sprintf("labels=on/parallel=%v", parallel), func(b *testing.B) {
			store := virtualKeyStore(b, "vk-1")
			p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
			if err != nil {
				b.Fatalf("Init: %v", err)
			}
			defer func() { _ = p.Cleanup() }()
			run(b, p, virtualKeyLabelValues(p, "vk-1"), parallel)
		})
	}
}

// BenchmarkActiveRequestSDKPath covers acquire and release without a transport slot, as the Go SDK runs them.
func BenchmarkActiveRequestSDKPath(b *testing.B) {
	p, err := Init(&Config{}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		b.Fatalf("Init: %v", err)
	}
	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		p.acquireActiveRequest(ctx, schemas.ChatCompletionRequest)
		p.releaseActiveRequest(ctx)
	}
}

// BenchmarkPostLLMHook covers the per-attempt hook and the start of the metric goroutine it spawns.
// The loop waits on the retries histogram, which is written after the upstream, queue wait and turn
// duration observations and before the overhead, cost and token metrics, so those later writes may still
// be running when the timer stops.
func BenchmarkPostLLMHook(b *testing.B) {
	p, err := Init(&Config{}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		b.Fatalf("Init: %v", err)
	}
	resp := overheadResponse()
	recorded := func() uint64 {
		fams, _ := p.registry.Gather()
		var n uint64
		for _, mf := range fams {
			if mf.GetName() == "bifrost_request_retries" {
				for _, m := range mf.GetMetric() {
					n += m.GetHistogram().GetSampleCount()
				}
			}
		}
		return n
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		ctx := newHookContext(schemas.ChatCompletionRequest)
		ctx.ResetUpstreamLatency()
		ctx.MarkAttemptStart()
		schemas.AddUpstreamLatency(ctx, time.Millisecond)
		schemas.RecordQueueWait(ctx, time.Millisecond)
		if _, _, err := p.PostLLMHook(ctx, resp, nil); err != nil {
			b.Fatalf("PostLLMHook: %v", err)
		}
	}
	for recorded() < uint64(b.N) {
		time.Sleep(time.Millisecond)
	}
}

// footprintKeyPrefix marks the virtual keys BenchmarkPerKeyFootprint records, so its series can be told apart in a scrape.
const footprintKeyPrefix = "0069d1f4-0000-4000-8000-"

// liveHeap returns the heap still reachable after a full collection.
func liveHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// footprintResponse is a chat response or stream chunk with usage, so the token and cost counters record.
func footprintResponse(reqType schemas.RequestType, chunkIndex int) *schemas.BifrostResponse {
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 120, CompletionTokens: 40, TotalTokens: 160},
	}}
	resp.PopulateExtraFields(reqType, schemas.OpenAI, "gpt-4o-mini", "gpt-4o-mini")
	resp.ChatResponse.ExtraFields.ChunkIndex = chunkIndex
	resp.ChatResponse.ExtraFields.Latency = 20
	return resp
}

// footprintContext is a hook context carrying the governance identity of virtual key i.
func footprintContext(reqType schemas.RequestType, i int) *schemas.BifrostContext {
	// No deadline: a context with one holds a goroutine until it passes.
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(startTimeKey, time.Now())
	ctx.SetValue(activeRequestTypeKey, reqType)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, fmt.Sprintf("%s%012d", footprintKeyPrefix, i))
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyName, "user-"+strconv.Itoa(i)+"-key")
	ctx.SetValue(schemas.BifrostContextKeyUserID, fmt.Sprintf("%s%012d", footprintKeyPrefix, i)) // counted by footprintSink too
	ctx.SetValue(schemas.BifrostContextKeyUserName, "Example User "+strconv.Itoa(i))
	ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "11111111-0000-4000-8000-000000000001")
	ctx.SetValue(schemas.BifrostContextKeySelectedKeyName, "openai-primary")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceTeamID, "22222222-0000-4000-8000-000000000002")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceTeamName, "engineering")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerID, "33333333-0000-4000-8000-000000000003")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerName, "example-co")
	ctx.ResetUpstreamLatency()
	ctx.MarkAttemptStart()
	schemas.AddUpstreamLatency(ctx, 1200*time.Millisecond)
	schemas.RecordQueueWait(ctx, 400*time.Microsecond)
	return ctx
}

// footprintMeasure runs f and returns the bytes it allocated and the peak heap above the starting
// live heap. The sampler collects before every reading, so the peak is what f keeps reachable.
func footprintMeasure(f func()) (allocated, peak uint64) {
	base := liveHeap()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	top := base
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		var m runtime.MemStats
		for {
			select {
			case <-done:
				return
			default:
			}
			runtime.GC()
			runtime.ReadMemStats(&m)
			top = max(top, m.HeapAlloc)
		}
	}()
	f()
	close(done)
	<-stopped
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, top - base
}

// footprintSink discards a scrape body, counting its bytes and the series lines that carry footprintKeyPrefix.
type footprintSink struct {
	bytes, series, text int
	partial             []byte // start of a line split across writes
}

func (s *footprintSink) Write(p []byte) (int, error) {
	s.bytes += len(p)
	for rest := p; len(rest) > 0; {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			s.partial = append(s.partial, rest...)
			break
		}
		line := rest[:i]
		if len(s.partial) > 0 {
			s.partial = append(s.partial, line...)
			line = s.partial
		}
		if bytes.Contains(line, []byte(footprintKeyPrefix)) {
			s.series++
			s.text += len(line) + 1
		}
		s.partial = s.partial[:0]
		rest = rest[i+1:]
	}
	return len(p), nil
}

// footprintScrape serves one /metrics scrape through the plugin's handler, reads the body to the
// end as a scraper would, and returns what was sent with what footprintMeasure saw.
func footprintScrape(b testing.TB, p *PrometheusPlugin, encoding string) (sink *footprintSink, allocated, peak uint64) {
	var req fasthttp.Request
	req.SetRequestURI("http://bifrost/metrics")
	if encoding != "" {
		req.Header.Set("Accept-Encoding", encoding)
	}
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	sink = &footprintSink{}
	var err error
	allocated, peak = footprintMeasure(func() {
		p.ServeMetrics(&ctx)
		err = ctx.Response.BodyWriteTo(sink)
	})
	footprintScrapeOK(b, &ctx, err)
	return sink, allocated, peak
}

// footprintScrapeTime times one uncompressed scrape with no heap sampling running beside it.
func footprintScrapeTime(b testing.TB, p *PrometheusPlugin) time.Duration {
	var req fasthttp.Request
	req.SetRequestURI("http://bifrost/metrics")
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	start := time.Now()
	p.ServeMetrics(&ctx)
	err := ctx.Response.BodyWriteTo(&footprintSink{})
	took := time.Since(start)
	footprintScrapeOK(b, &ctx, err)
	return took
}

// footprintScrapeOK fails the benchmark unless the scrape answered 200 and its body was sent whole.
func footprintScrapeOK(b testing.TB, ctx *fasthttp.RequestCtx, err error) {
	b.Helper()
	if code := ctx.Response.StatusCode(); code != fasthttp.StatusOK {
		b.Fatalf("scrape answered %d", code)
	}
	if err != nil {
		b.Fatalf("scrape body: %v", err)
	}
}

// footprintKeyCount is the number of virtual keys the footprint benchmarks record: BIFROST_TELEMETRY_BENCH_KEYS, default 7001.
func footprintKeyCount(b *testing.B) int {
	v := os.Getenv("BIFROST_TELEMETRY_BENCH_KEYS")
	if v == "" {
		return 7001
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		b.Fatalf("BIFROST_TELEMETRY_BENCH_KEYS = %q, want a positive integer", v)
	}
	return n
}

// footprintCatalog prices gpt-4o-mini, so the footprint benchmarks record the cost counter too.
func footprintCatalog(b *testing.B) *modelcatalog.ModelCatalog {
	ds := testDatasheet(b, nil)
	ds.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
		{Model: "gpt-4o-mini", Provider: string(schemas.OpenAI), Mode: "chat", InputCostPerToken: new(15e-8), OutputCostPerToken: new(6e-7)},
	})
	return catalogWithDatasheetForTest(b, ds)
}

// footprintDrain waits for the metric goroutines PostLLMHook started, down to idle goroutines.
func footprintDrain(b *testing.B, idle int) {
	for deadline := time.Now().Add(10 * time.Second); runtime.NumGoroutine() > idle; {
		if time.Now().After(deadline) {
			b.Fatalf("metric goroutines still running: %d, idle %d", runtime.NumGoroutine(), idle)
		}
		runtime.Gosched()
	}
}

// footprintTrace is a completed trace of one A2A operation or one priced relay call by virtual key i.
func footprintTrace(scenario string, i int) *schemas.Trace {
	attrs := map[string]any{
		schemas.AttrBifrostVirtualKeyID:   fmt.Sprintf("%s%012d", footprintKeyPrefix, i),
		schemas.AttrBifrostVirtualKeyName: "user-" + strconv.Itoa(i) + "-key",
		schemas.AttrBifrostTeamID:         "22222222-0000-4000-8000-000000000002",
		schemas.AttrBifrostTeamName:       "engineering",
		schemas.AttrBifrostCustomerID:     "33333333-0000-4000-8000-000000000003",
		schemas.AttrBifrostCustomerName:   "example-co",
	}
	span := &schemas.Span{Kind: schemas.SpanKindA2AOperation, Status: schemas.SpanStatusOk, Attributes: attrs}
	trace := &schemas.Trace{Spans: []*schemas.Span{span}}
	if scenario == "a2a" {
		attrs[schemas.AttrBifrostA2AOperationName], attrs[schemas.AttrA2AMethodName] = "SendMessage", "SendMessage"
		attrs[schemas.AttrBifrostA2AUpstreamTransport], attrs[schemas.AttrBifrostA2AOperationDurationMs] = "GRPC", int64(250)
		return trace
	}
	span.Kind = schemas.SpanKindRelay
	attrs[schemas.AttrBifrostRelayName], attrs[schemas.AttrHTTPRequestMethod] = "tavily", "POST"
	attrs[schemas.AttrBifrostRelayRoutePath], attrs[schemas.AttrHTTPResponseStatusCode] = "/search", 200
	attrs[schemas.AttrBifrostRelayUpstreamDurationMs], attrs[schemas.AttrBifrostRelayDurationMs] = 500.0, 750.0
	attrs[schemas.AttrBifrostRelayCost] = 0.002
	trace.RootSpan = &schemas.Span{Attributes: map[string]any{schemas.AttrBifrostOverheadDurationMs: 3.0}}
	return trace
}

// footprintPopulate records one request per key and waits for the metrics to land. unary is one
// completed request; stream adds a first and a later chunk before the final one.
func footprintPopulate(b *testing.B, p *PrometheusPlugin, scenario string, keys int) {
	idle := runtime.NumGoroutine()
	post := func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse) {
		if _, _, err := p.PostLLMHook(ctx, resp, nil); err != nil {
			b.Fatalf("PostLLMHook: %v", err)
		}
	}
	switch scenario {
	case "unary":
		resp := footprintResponse(schemas.ChatCompletionRequest, 0)
		for i := range keys {
			post(footprintContext(schemas.ChatCompletionRequest, i), resp)
		}
	case "mcp":
		resp := &schemas.BifrostMCPResponse{ExtraFields: schemas.BifrostMCPResponseExtraFields{
			MCPRequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "ctx7", ToolName: "query-docs", Latency: 250,
		}}
		for i := range keys {
			if _, _, err := p.PostMCPHook(footprintContext(schemas.ChatCompletionRequest, i), resp, nil); err != nil {
				b.Fatalf("PostMCPHook: %v", err)
			}
		}
	case "a2a", "relay":
		for i := range keys {
			if err := p.Inject(context.Background(), footprintTrace(scenario, i)); err != nil {
				b.Fatalf("Inject: %v", err)
			}
		}
	default:
		first := footprintResponse(schemas.ChatCompletionStreamRequest, 0)
		later := footprintResponse(schemas.ChatCompletionStreamRequest, 1)
		for i := range keys {
			ctx := footprintContext(schemas.ChatCompletionStreamRequest, i)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
			post(ctx, first)
			post(ctx, later)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			post(ctx, later)
		}
	}
	footprintDrain(b, idle)
}

// BenchmarkPerKeyFootprint measures what one more virtual key costs: heap retained by its metric
// series, the series and text it adds to a scrape, and the memory one scrape needs, plain and gzipped.
// Run it with -benchtime=1x; ns/op is not reported because one iteration is the whole population.
func BenchmarkPerKeyFootprint(b *testing.B) {
	keys := footprintKeyCount(b)
	mc := footprintCatalog(b)
	// unary-nokeys is unary with the virtual key labels off, the default: nothing grows with keys.
	for _, scenario := range []string{"unary", "stream", "mcp", "a2a", "relay", "unary-nokeys"} {
		b.Run(scenario, func(b *testing.B) {
			keyLabels := scenario != "unary-nokeys"
			var heap, series, text, alloc, peak, gzText, gzAlloc, gzPeak, scrapeTime float64
			for b.Loop() {
				before := liveHeap()
				p, err := Init(&Config{VirtualKeyLabelsEnabled: &keyLabels}, mc, bifrost.NewDefaultLogger(schemas.LogLevelError))
				if err != nil {
					b.Fatalf("Init: %v", err)
				}
				footprintPopulate(b, p, strings.TrimSuffix(scenario, "-nokeys"), keys)
				heap += float64(liveHeap() - before)

				sink, allocated, top := footprintScrape(b, p, "")
				series += float64(sink.series)
				text += float64(sink.text)
				alloc += float64(allocated)
				peak += float64(top)
				sink, allocated, top = footprintScrape(b, p, "gzip")
				gzText += float64(sink.bytes)
				gzAlloc += float64(allocated)
				gzPeak += float64(top)
				scrapeTime += float64(footprintScrapeTime(b, p))
				runtime.KeepAlive(p)
			}
			per := float64(b.N) * float64(keys)
			b.ReportMetric(0, "ns/op")
			b.ReportMetric(heap/per, "heap-B/key")
			b.ReportMetric(series/per, "series/key")
			b.ReportMetric(text/per, "scrape-B/key")
			b.ReportMetric(alloc/per, "scrape-alloc-B/key")
			b.ReportMetric(peak/per, "scrape-peak-B/key")
			b.ReportMetric(scrapeTime/per, "scrape-ns/key")
			b.ReportMetric(gzText/per, "gzip-scrape-B/key")
			b.ReportMetric(gzAlloc/per, "gzip-scrape-alloc-B/key")
			b.ReportMetric(gzPeak/per, "gzip-scrape-peak-B/key")
		})
	}
}

// BenchmarkRecordPerKey measures one request for a virtual key that already has its series, with
// many keys present: the hook plus the metric goroutine it starts, which the loop waits for.
func BenchmarkRecordPerKey(b *testing.B) {
	keys := footprintKeyCount(b)
	p, err := Init(&Config{VirtualKeyLabelsEnabled: boolPtr(true)}, footprintCatalog(b), bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		b.Fatalf("Init: %v", err)
	}
	footprintPopulate(b, p, "unary", keys)
	ctxs := make([]*schemas.BifrostContext, keys)
	for i := range ctxs {
		ctxs[i] = footprintContext(schemas.ChatCompletionRequest, i)
	}
	resp := footprintResponse(schemas.ChatCompletionRequest, 0)
	idle := runtime.NumGoroutine()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := p.PostLLMHook(ctxs[i%keys], resp, nil); err != nil {
			b.Fatalf("PostLLMHook: %v", err)
		}
		// Drain in batches so the goroutines do not pile up and contend.
		if i%256 == 255 {
			footprintDrain(b, idle)
		}
	}
	footprintDrain(b, idle)
}

// BenchmarkPushGatewayPush measures one push with many keys present: the payload sent and the memory
// building it needs. Run it with -benchtime=1x.
func BenchmarkPushGatewayPush(b *testing.B) {
	keys := footprintKeyCount(b)
	p, err := Init(&Config{VirtualKeyLabelsEnabled: boolPtr(true)}, footprintCatalog(b), bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		b.Fatalf("Init: %v", err)
	}
	footprintPopulate(b, p, "unary", keys)

	var pushes, received atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
		pushes.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	// A long interval, so only the initial push and the ones measured below are sent.
	if err := p.EnablePushGateway(&PushGatewayConfig{Enabled: true, PushGatewayURL: schemas.NewSecretVar(srv.URL), PushInterval: 3600}); err != nil {
		b.Fatalf("EnablePushGateway: %v", err)
	}
	defer p.DisablePushGateway()
	for deadline := time.Now().Add(30 * time.Second); pushes.Load() == 0; {
		if time.Now().After(deadline) {
			b.Fatal("fake push gateway received no initial push within 30s")
		}
		time.Sleep(time.Millisecond)
	}

	var sent, alloc, peak float64
	for b.Loop() {
		start := received.Load()
		allocated, top := footprintMeasure(func() { p.doPush(context.Background()) })
		sent += float64(received.Load() - start)
		alloc += float64(allocated)
		peak += float64(top)
	}
	per := float64(b.N) * float64(keys)
	b.ReportMetric(0, "ns/op")
	b.ReportMetric(sent/per, "push-B/key")
	b.ReportMetric(alloc/per, "push-alloc-B/key")
	b.ReportMetric(peak/per, "push-peak-B/key")
}

// catalogWithDatasheetForTest returns a test model catalog over ds that is
// cleaned up when the test ends, failing the test if it cannot be built.
func catalogWithDatasheetForTest(t testing.TB, ds *datasheet.Store) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalogWithDatasheet(ds)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// testDatasheet returns a test datasheet over a live store of its own, closed when the test ends.
func testDatasheet(t testing.TB, baseModelIndex map[string]string) *datasheet.Store {
	t.Helper()
	ds, err := datasheet.NewTestStore(baseModelIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ds.Close)
	return ds
}

const (
	benchVirtualKeys  = 10000
	benchModelsPerKey = 4
)

// newVirtualKeyBench builds a plugin following benchVirtualKeys live keys and returns it with a
// function that closes both.
func newVirtualKeyBench(b *testing.B) (*livestore.Store, *PrometheusPlugin, func()) {
	b.Helper()
	store, err := livestore.New()
	if err != nil {
		b.Fatal(err)
	}
	records := make([]livestore.Record, 0, benchVirtualKeys)
	for i := range benchVirtualKeys {
		records = append(records, livestore.Rec(store.Collections.VirtualKeys, &registry.VirtualKey{ID: "vk-" + strconv.Itoa(i), Name: "key-" + strconv.Itoa(i)}))
	}
	if err := store.LoadRecords(context.Background(), records); err != nil {
		b.Fatal(err)
	}
	p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		b.Fatal(err)
	}
	return store, p, func() {
		_ = p.Cleanup()
		store.Close()
	}
}

// BenchmarkVirtualKeyRemovalPublish times the store publish that removes a key, which is what
// holds the live store's lock. The subscriber only counts the removal and queues the key, so the
// series count does not enter it; the worker is stopped so its deletes, timed by
// BenchmarkDeleteVirtualKeyMetrics, neither compete with the publish nor pile up.
func BenchmarkVirtualKeyRemovalPublish(b *testing.B) {
	ctx := context.Background()
	var (
		store      *livestore.Store
		closeBench func()
	)
	defer func() {
		if closeBench != nil {
			closeBench()
		}
	}()
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		// A removed key can't be re-added without a database, so the keys are rebuilt once all
		// of them have been removed.
		if i%benchVirtualKeys == 0 {
			b.StopTimer()
			if closeBench != nil {
				closeBench()
			}
			var p *PrometheusPlugin
			store, p, closeBench = newVirtualKeyBench(b)
			close(p.virtualKeyDeleteStop)
			p.virtualKeyDeleteWG.Wait()
			p.virtualKeyDeleteStop = nil
			b.StartTimer()
		}
		if err := store.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-" + strconv.Itoa(i%benchVirtualKeys), Remove: true}}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDeleteVirtualKeyMetrics times the background delete of one key's series among
// benchVirtualKeys keys of series.
func BenchmarkDeleteVirtualKeyMetrics(b *testing.B) {
	_, p, closeBench := newVirtualKeyBench(b)
	defer closeBench()
	vecs := []*groupCounter{
		p.UpstreamRequestsTotal, p.SuccessRequestsTotal, p.CacheReadInputTokensTotal,
		p.InputTokensTotal, p.OutputTokensTotal, p.CostTotal,
	}
	populate := func(id string) {
		for m := range benchModelsPerKey {
			labels := getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{
				"virtual_key_id": id, "virtual_key_name": "name-" + id, "model": "model-" + strconv.Itoa(m),
			})
			for _, vec := range vecs {
				vec.WithLabelValues(labels...).Inc()
			}
		}
	}
	for i := range benchVirtualKeys {
		populate("vk-" + strconv.Itoa(i))
	}
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		populate("vk-0")
		b.StartTimer()
		p.deleteVirtualKeyMetrics("vk-0")
	}
}

// BenchmarkDeleteVirtualKeyMetricsBatch times one worker pass over a batch of removed keys, which
// walks each group once however many keys the batch holds.
func BenchmarkDeleteVirtualKeyMetricsBatch(b *testing.B) {
	_, p, closeBench := newVirtualKeyBench(b)
	defer closeBench()
	const batch = 16
	populate := func(id string) {
		for m := range benchModelsPerKey {
			labels := getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{
				"virtual_key_id": id, "virtual_key_name": "name-" + id, "model": "model-" + strconv.Itoa(m),
			})
			p.UpstreamRequestsTotal.WithLabelValues(labels...).Inc()
			p.CostTotal.WithLabelValues(labels...).Inc()
		}
	}
	for i := range benchVirtualKeys {
		populate("vk-" + strconv.Itoa(i))
	}
	ids := make([]string, batch)
	for i := range ids {
		ids[i] = "vk-" + strconv.Itoa(i)
	}
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		for _, id := range ids {
			populate(id)
		}
		b.StartTimer()
		p.deleteVirtualKeyMetrics(ids...)
	}
}

// newShutdownBarrierPlugin returns a plugin over a store holding vk-1, with a series for that key
// and the store's subscriber already removed, as Cleanup leaves it before it waits.
func newShutdownBarrierPlugin(t *testing.T) (*livestore.Store, *PrometheusPlugin, []string) {
	t.Helper()
	store, err := livestore.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err := store.LoadRecords(context.Background(), []livestore.Record{
		livestore.Rec(store.Collections.VirtualKeys, &registry.VirtualKey{ID: "vk-1", Name: "name-1"}),
	}); err != nil {
		t.Fatal(err)
	}
	p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Cleanup() })
	labels := getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{"virtual_key_id": "vk-1", "virtual_key_name": "name-1"})
	p.UpstreamRequestsTotal.WithLabelValues(labels...).Inc()
	return store, p, labels
}

// admitObservation admits one observation the way PostLLMHook does and returns its release. The
// release is idempotent and is also registered with t.Cleanup, which runs before the fixture's
// Cleanup, so a failed assertion cannot leave Cleanup waiting on work the test never released.
func admitObservation(t *testing.T, p *PrometheusPlugin) func() {
	t.Helper()
	if !p.beginObservation() {
		t.Fatal("observation refused before Cleanup")
	}
	var once sync.Once
	release := func() { once.Do(p.inflight.Done) }
	t.Cleanup(release)
	return release
}

// startCleanup runs Cleanup in the background and returns once it is blocked waiting for the
// in-flight work the test holds. It must run inside a synctest bubble, whose Wait returns only when
// every goroutine is durably blocked, so Cleanup has refused new work, unsubscribed and reached
// its inflight wait by then. The returned channel closes when Cleanup returns.
func startCleanup(t *testing.T, p *PrometheusPlugin) <-chan struct{} {
	t.Helper()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		if err := p.Cleanup(); err != nil {
			t.Error(err)
		}
	}()
	synctest.Wait()
	if !p.observationsClosed() {
		t.Fatal("Cleanup did not begin")
	}
	return returned
}

// requireCleanupBlocked fails when Cleanup has returned, or has closed the delete queue, while
// in-flight work it accepted has not finished.
func requireCleanupBlocked(t *testing.T, p *PrometheusPlugin, returned <-chan struct{}) {
	t.Helper()
	select {
	case <-returned:
		t.Fatal("Cleanup returned before in-flight work finished")
	default:
	}
	p.virtualKeyDeleteMu.Lock()
	closed := p.virtualKeyDeleteClosed
	p.virtualKeyDeleteMu.Unlock()
	if closed {
		t.Fatal("Cleanup closed the delete queue before in-flight work finished")
	}
}

// A subscriber callback the collection captured before Cleanup unsubscribed can still be running
// when Cleanup starts. Cleanup must wait for it to queue its id, or the deletion would be left
// pending and the final push would carry the deleted key's series. The test holds the delete
// queue's mutex, so the real callback stops in enqueueVirtualKeyDelete after it registered as
// in-flight work and counted the deletion. A goroutine blocked on a sync.Mutex is not durably
// blocked for synctest, so this test polls in real time instead of using a bubble.
func TestCleanupJoinsCapturedSubscriberCallback(t *testing.T) {
	store, p, _ := newShutdownBarrierPlugin(t)
	var unlock sync.Once
	release := func() { unlock.Do(p.virtualKeyDeleteMu.Unlock) }
	p.virtualKeyDeleteMu.Lock()
	t.Cleanup(release) // a failed assertion must not leave Cleanup waiting on the callback

	refreshed := make(chan struct{})
	go func() {
		defer close(refreshed)
		if err := store.Refresh(context.Background(), []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-1", Remove: true}}); err != nil {
			t.Error(err)
		}
	}()
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(time.Millisecond)
		}
	}
	// The callback counts the deletion, then blocks on the mutex the test holds.
	waitFor("the callback to start", func() bool { return p.virtualKeyDeletions.Load() == 1 })

	// Cleanup must not need the mutex before it waits for the callback.
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		if err := p.Cleanup(); err != nil {
			t.Error(err)
		}
	}()
	waitFor("Cleanup to begin", p.observationsClosed)
	time.Sleep(100 * time.Millisecond) // lets a Cleanup that ignored the callback move past its wait
	select {
	case <-returned:
		t.Fatal("Cleanup returned before the in-flight callback finished")
	case <-p.virtualKeyDeleteStop:
		t.Fatal("Cleanup stopped the delete worker before the in-flight callback finished")
	default:
	}

	release() // the callback queues its id
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Cleanup did not return after the callback finished")
	}
	<-refreshed
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 0 {
		t.Fatalf("series after Cleanup = %d, want the deleted key's series drained", got)
	}
}

// An observation accepted before Cleanup, whose settlement queues a deletion because its key was
// removed meanwhile, must be drained before Cleanup returns.
func TestCleanupJoinsAcceptedObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, p, labels := newShutdownBarrierPlugin(t)
		release := admitObservation(t, p) // what PostLLMHook does before it starts the goroutine
		observed, pending := p.virtualKeyMetricLabels(labels, p.virtualKeyLabels.bifrost)
		if pending.id != "vk-1" {
			t.Fatalf("pending = %q, want the live key id", pending.id)
		}
		returned := startCleanup(t, p)
		requireCleanupBlocked(t, p, returned)

		// The subscriber is gone, so the removal is published without a notification and the
		// deletion count stays put; settlement rechecks the store because Cleanup has begun.
		if err := store.Refresh(context.Background(), []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-1", Remove: true}}); err != nil {
			t.Fatal(err)
		}
		p.UpstreamRequestsTotal.WithLabelValues(observed...).Inc() // recreates the series
		p.settleVirtualKeyMetrics(pending)
		// The observation is still admitted, so the worker is running: settlement's recheck must
		// have queued the id and the worker must delete it before Cleanup's sweep could.
		p.flushVirtualKeyDeletes()
		if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 0 {
			t.Fatalf("series before the observation finished = %d, want the recheck's delete to have removed it", got)
		}
		requireCleanupBlocked(t, p, returned)
		release()

		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatal("Cleanup did not return after the observation finished")
		}
		if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 0 {
			t.Fatalf("series after Cleanup = %d, want the recreated series drained", got)
		}
	})
}

// Work that arrives once Cleanup has closed the queue is deleted inline and nothing stays queued.
func TestEnqueueAfterCleanupDeletesInline(t *testing.T) {
	_, p, _ := newShutdownBarrierPlugin(t)
	if err := p.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 1 {
		t.Fatalf("live series after Cleanup = %d, want 1", got)
	}
	p.enqueueVirtualKeyDelete("vk-1")
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 0 {
		t.Fatalf("series after a late enqueue = %d, want 0", got)
	}
	if p.beginObservation() {
		t.Fatal("work accepted after Cleanup")
	}
}

// virtualKeyStore returns a store holding the given keys.
func virtualKeyStore(t testing.TB, ids ...string) *livestore.Store {
	t.Helper()
	store, err := livestore.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	records := make([]livestore.Record, 0, len(ids))
	for _, id := range ids {
		records = append(records, livestore.Rec(store.Collections.VirtualKeys, &registry.VirtualKey{ID: id, Name: "name-" + id}))
	}
	if err := store.LoadRecords(context.Background(), records); err != nil {
		t.Fatal(err)
	}
	return store
}

// metricLabels returns the label values of the series of a family, by label name, one map per series.
func metricLabels(t *testing.T, p *PrometheusPlugin, family string) []map[string]string {
	t.Helper()
	families, err := p.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, mf := range families {
		if mf.GetName() != family {
			continue
		}
		for _, metric := range mf.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			out = append(out, labels)
		}
	}
	return out
}

// With the labels on, the guard blanks the key labels of a key the store lacks and leaves the
// other labels alone. With them off, the lists no longer hold those labels and the provider-key
// and complexity labels that sit at their old positions must come through untouched.
func TestVirtualKeyGuardUsesFinalLabelIndexes(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("labels_enabled=%v", enabled), func(t *testing.T) {
			store := virtualKeyStore(t, "vk-live")
			p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(enabled)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Cleanup() })

			requestCtx := newHookContext(schemas.ChatCompletionRequest)
			requestCtx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-missing")
			requestCtx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyName, "name-missing")
			requestCtx.SetValue(schemas.BifrostContextKeySelectedKeyID, "pk-1")
			requestCtx.SetValue(schemas.BifrostContextKeySelectedKeyName, "provider-key")
			requestCtx.SetValue(schemas.BifrostContextKeyGovernanceComplexityTier, "COMPLEX")
			requestCtx.SetValue(schemas.BifrostContextKeyGovernanceComplexityMechanism, "semantic")
			response := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
			response.PopulateExtraFields(schemas.ChatCompletionRequest, schemas.OpenAI, "mock", "mock")
			if _, _, err := p.PostLLMHook(requestCtx, response, nil); err != nil {
				t.Fatal(err)
			}
			waitForCounter(t, p.registry, "bifrost_upstream_requests_total", 1)

			series := metricLabels(t, p, "bifrost_upstream_requests_total")
			if len(series) != 1 {
				t.Fatalf("series = %d, want 1", len(series))
			}
			got := series[0]
			for label, want := range map[string]string{"selected_key_id": "pk-1", "selected_key_name": "provider-key", "complexity_tier": "COMPLEX", "complexity_mechanism": "semantic"} {
				if got[label] != want {
					t.Errorf("%s = %q, want %q", label, got[label], want)
				}
			}
			for _, label := range []string{"virtual_key_id", "virtual_key_name"} {
				value, present := got[label]
				if enabled && (!present || value != "") {
					t.Errorf("%s = %q (present %v), want the blanked label", label, value, present)
				}
				if !enabled && present {
					t.Errorf("%s present with the labels off", label)
				}
			}
		})
	}
}

// For every metric family the guard blanks exactly the key labels of the final list, and does
// nothing when the labels are off.
func TestVirtualKeyGuardBlanksOnlyKeyLabels(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		store := virtualKeyStore(t, "vk-live")
		p, err := Init(&Config{VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(enabled)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Cleanup() })
		families := map[string]struct {
			names   []string
			indexes virtualKeyLabelIndexes
		}{
			"bifrost": {p.bifrostLabelNames, p.virtualKeyLabels.bifrost},
			"mcp":     {p.mcpLabelNames, p.virtualKeyLabels.mcp},
			"a2a":     {p.a2aLabels, p.virtualKeyLabels.a2a},
			"relay":   {p.relayLabels, p.virtualKeyLabels.relay},
		}
		for name, family := range families {
			labels := slices.Clone(family.names)
			got, pending := p.virtualKeyMetricLabels(labels, family.indexes)
			if pending.id != "" {
				t.Errorf("enabled=%v %s: a missing key left a pending check", enabled, name)
			}
			for i, label := range family.names {
				blanked := enabled && (label == "virtual_key_id" || label == "virtual_key_name")
				want := label
				if blanked {
					want = ""
				}
				if got[i] != want {
					t.Errorf("enabled=%v %s: label %s = %q, want %q", enabled, name, label, got[i], want)
				}
			}
		}
	}
}

// A removal the plugin never hears about, because Cleanup has already unsubscribed, still ends
// with the series gone: settlement rechecks the store once Cleanup has begun.
func TestCleanupRecheckKeyWhenNotificationIsSuppressed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, p, labels := newShutdownBarrierPlugin(t)
		release := admitObservation(t, p)
		observed, pending := p.virtualKeyMetricLabels(labels, p.virtualKeyLabels.bifrost)
		returned := startCleanup(t, p)
		if err := store.Refresh(context.Background(), []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-1", Remove: true}}); err != nil {
			t.Fatal(err)
		}
		if got := p.virtualKeyDeletions.Load(); got != 0 {
			t.Fatalf("deletion count = %d, the removal must go unnoticed by the plugin", got)
		}
		p.UpstreamRequestsTotal.WithLabelValues(observed...).Inc()
		p.settleVirtualKeyMetrics(pending)
		// Still admitted, so the worker is running: the recheck alone must clear the series.
		p.flushVirtualKeyDeletes()
		if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 0 {
			t.Fatalf("series before the observation finished = %d, want the recheck's delete to have removed it", got)
		}
		release()
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatal("Cleanup did not return after the observation finished")
		}
		if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 0 {
			t.Fatalf("series after Cleanup = %d, want 0", got)
		}
	})
}

// A removal the store delivers while the plugin is subscribed is counted, and an observation that
// recreates the key's series afterwards is queued again when it settles. The flush before release
// shows the settlement's delete removed the series, not Cleanup's sweep.
func TestCleanupDrainsDeliveredNotification(t *testing.T) {
	store, p, labels := newShutdownBarrierPlugin(t)
	release := admitObservation(t, p)
	observed, pending := p.virtualKeyMetricLabels(labels, p.virtualKeyLabels.bifrost)
	if err := store.Refresh(context.Background(), []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-1", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	if got := p.virtualKeyDeletions.Load(); got != 1 {
		t.Fatalf("deletion count = %d, want the delivered notification counted", got)
	}
	p.flushVirtualKeyDeletes()
	p.UpstreamRequestsTotal.WithLabelValues(observed...).Inc() // recreates the series after the delete
	p.settleVirtualKeyMetrics(pending)
	p.flushVirtualKeyDeletes()
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 0 {
		t.Fatalf("series before Cleanup = %d, want the settlement's delete to have removed it", got)
	}
	release()
	if err := p.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 0 {
		t.Fatalf("series after Cleanup = %d, want 0", got)
	}
}

// An id still queued when Cleanup starts is drained by it. The key stays in the store and the id is
// staged without waking the worker, so the sweep, which only deletes keys the store lacks, cannot
// be what removes the series.
func TestCleanupDrainsStagedDeletion(t *testing.T) {
	_, p, labels := newShutdownBarrierPlugin(t)
	release := admitObservation(t, p)
	observed, pending := p.virtualKeyMetricLabels(labels, p.virtualKeyLabels.bifrost)
	p.UpstreamRequestsTotal.WithLabelValues(observed...).Inc() // the observation's write
	p.settleVirtualKeyMetrics(pending)
	p.virtualKeyDeleteMu.Lock()
	p.virtualKeyDeletePending = append(p.virtualKeyDeletePending, "vk-1") // an enqueue the worker has not been woken for
	p.virtualKeyDeleteMu.Unlock()
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 1 {
		t.Fatalf("series before Cleanup = %d, want the key's series still present", got)
	}
	release()
	if err := p.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 0 {
		t.Fatalf("series after Cleanup = %d, want 0", got)
	}
}

// A batch that repeats an id deletes the series of every key it names and leaves other keys' alone.
func TestVirtualKeyDeleteBatchWithRepeatedID(t *testing.T) {
	_, p, _ := newShutdownBarrierPlugin(t) // holds a series for vk-1
	for _, id := range []string{"vk-2", "vk-3"} {
		p.UpstreamRequestsTotal.WithLabelValues(getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{"virtual_key_id": id})...).Inc()
	}
	// Stage the ids without waking the worker, so one drain takes them all.
	p.virtualKeyDeleteMu.Lock()
	p.virtualKeyDeletePending = append(p.virtualKeyDeletePending, "vk-1", "vk-1", "vk-2")
	p.virtualKeyDeleteMu.Unlock()
	p.flushVirtualKeyDeletes()
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 1 {
		t.Fatalf("series after the drain = %d, want only the key that was not queued", got)
	}
	if got := p.UpstreamRequestsTotal.DeletePartialMatch(prometheus.Labels{"virtual_key_id": "vk-3"}); got != 1 {
		t.Fatalf("remaining series for vk-3 = %d, want 1", got)
	}
}

// Cleanup's sweep deletes the series of a key the store lost without a notification the plugin
// received, before the final push gathers the registry.
func TestCleanupSweepsKeysRemovedWithoutNotification(t *testing.T) {
	// Every push body in arrival order, so the final push can be told apart from the initial one.
	bodies := make(chan string, 4)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			body = zr
		}
		data, _ := io.ReadAll(body)
		bodies <- string(data)
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	store := virtualKeyStore(t, "vk-1", "vk-2")
	p, err := Init(&Config{
		VirtualKeys:             store.Collections.VirtualKeys,
		VirtualKeyLabelsEnabled: boolPtr(true),
	}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Cleanup() })
	for _, id := range []string{"vk-1", "vk-2"} {
		labels := getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{"virtual_key_id": id, "virtual_key_name": "name-" + id})
		p.UpstreamRequestsTotal.WithLabelValues(labels...).Inc()
	}
	// The push loop starts only now, so its initial push gathers both series; with an hour's
	// interval, the next body is Cleanup's final push.
	if err := p.EnablePushGateway(&PushGatewayConfig{Enabled: true, PushGatewayURL: schemas.NewSecretVar(gateway.URL), JobName: "sweep", PushInterval: 3600}); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-bodies:
		if !strings.Contains(body, `virtual_key_id="vk-1"`) || !strings.Contains(body, `virtual_key_id="vk-2"`) {
			t.Fatalf("initial push lacks a key's series:\n%s", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("push gateway received no initial payload")
	}
	// The plugin has stopped listening, as when a callback copied before Cleanup lands late.
	p.virtualKeyUnsubscribe()
	if err := store.Refresh(context.Background(), []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-1", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 2 {
		t.Fatalf("series before Cleanup = %d, want 2", got)
	}
	if err := p.Cleanup(); err != nil {
		t.Fatal(err)
	}
	for _, series := range metricLabels(t, p, "bifrost_upstream_requests_total") {
		if series["virtual_key_id"] == "vk-1" {
			t.Fatal("the removed key's series survived Cleanup")
		}
	}
	if got := testutil.CollectAndCount(p.UpstreamRequestsTotal); got != 1 {
		t.Fatalf("series after Cleanup = %d, want the live key's", got)
	}
	// Cleanup's final push is the only push after the initial one (the interval is an hour).
	var pushed string
	select {
	case pushed = <-bodies:
	default:
		t.Fatal("push gateway received no payload from Cleanup's final push")
	}
	if strings.Contains(pushed, `virtual_key_id="vk-1"`) {
		t.Fatal("the final push carried the removed key's series")
	}
	if !strings.Contains(pushed, `virtual_key_id="vk-2"`) {
		t.Fatalf("the final push is missing the live key's series:\n%s", pushed)
	}
}

// synchronousWriter is one path that records metrics labelled with a virtual key on its caller's
// goroutine. Every write carries the key vk-1.
type synchronousWriter struct {
	name   string
	family string
	write  func(t *testing.T, p *PrometheusPlugin)
}

// synchronousWriters lists the transport overhead, Inject and PostMCPHook writers.
func synchronousWriters() []synchronousWriter {
	inject := func(t *testing.T, p *PrometheusPlugin, trace *schemas.Trace) {
		if err := p.Inject(context.Background(), trace); err != nil {
			t.Error(err)
		}
	}
	spanTrace := func(scenario string) *schemas.Trace {
		trace := footprintTrace(scenario, 1)
		trace.Spans[0].Attributes[schemas.AttrBifrostVirtualKeyID] = "vk-1"
		return trace
	}
	return []synchronousWriter{
		{"transport overhead", "bifrost_overhead_latency_microseconds", func(t *testing.T, p *PrometheusPlugin) {
			root := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			root.ResetUpstreamLatency()
			slot := &overheadSlot{start: time.Now()}
			slot.capture.Store(&overheadCapture{labels: virtualKeyLabelValues(p, "vk-1"), root: root})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(overheadSlotKey, slot)
			if err := p.HTTPTransportPostHook(ctx, &schemas.HTTPRequest{}, &schemas.HTTPResponse{}); err != nil {
				t.Error(err)
			}
		}},
		{"Inject components", "bifrost_overhead_component_microseconds", func(t *testing.T, p *PrometheusPlugin) {
			p.pendingOverheadLabels.Store("trace-1", &pendingOverheadEntry{labels: virtualKeyLabelValues(p, "vk-1"), createdAt: time.Now()})
			root := &schemas.Span{Kind: schemas.SpanKindHTTPRequest, Attributes: map[string]any{schemas.AttrBifrostOverheadDurationMs: 5.0}}
			inject(t, p, &schemas.Trace{InternalID: "trace-1", RootSpan: root, Spans: []*schemas.Span{root}})
			if _, ok := p.pendingOverheadLabels.Load("trace-1"); ok {
				t.Error("Inject left its breakdown handoff behind")
			}
		}},
		{"Inject A2A", "bifrost_a2a_client_operation_duration_seconds", func(t *testing.T, p *PrometheusPlugin) {
			inject(t, p, spanTrace("a2a"))
		}},
		{"Inject relay", "bifrost_relay_operation_duration_seconds", func(t *testing.T, p *PrometheusPlugin) {
			inject(t, p, spanTrace("relay"))
		}},
		{"PostMCPHook", "bifrost_mcp_client_operation_duration_seconds", func(t *testing.T, p *PrometheusPlugin) {
			ctx := footprintContext(schemas.ChatCompletionRequest, 1)
			ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-1")
			resp := &schemas.BifrostMCPResponse{ExtraFields: schemas.BifrostMCPResponseExtraFields{
				MCPRequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "ctx7", ToolName: "query-docs", Latency: 250,
			}}
			bifrostErr := &schemas.BifrostError{}
			gotResp, gotErr, err := p.PostMCPHook(ctx, resp, bifrostErr)
			if gotResp != resp || gotErr != bifrostErr || err != nil {
				t.Errorf("PostMCPHook = (%p, %p, %v), want its arguments unchanged (%p, %p, nil)", gotResp, gotErr, err, resp, bifrostErr)
			}
		}},
	}
}

// virtualKeyLabelValues returns values for the default labels that name the given key.
func virtualKeyLabelValues(p *PrometheusPlugin, id string) []string {
	return getPrometheusLabelValues(p.defaultBifrostLabels, map[string]string{"virtual_key_id": id, "virtual_key_name": "name-" + id})
}

// Cleanup waits for every synchronous writer it admitted. The writer is paused after its key check
// and before its write, by the hash its metric group computes to look the series up, and its key is
// removed meanwhile, so a Cleanup that did not wait would sweep before the write recreates the key's
// series and the final push could carry it.
func TestCleanupJoinsSynchronousWriters(t *testing.T) {
	for _, writer := range synchronousWriters() {
		t.Run(writer.name, func(t *testing.T) {
			var mu sync.Mutex
			var bodies [][]byte
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				zr, err := gzip.NewReader(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				body, err := io.ReadAll(zr)
				if err != nil {
					t.Error(err)
				}
				mu.Lock()
				defer mu.Unlock()
				bodies = append(bodies, body)
			}))
			defer gateway.Close()
			pushes := func() [][]byte {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(bodies)
			}
			waitFor := func(what string, cond func() bool) {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("timed out waiting for %s", what)
					}
				}
			}

			store := virtualKeyStore(t, "vk-1", "vk-2")
			p, err := Init(&Config{
				VirtualKeys: store.Collections.VirtualKeys, VirtualKeyLabelsEnabled: boolPtr(true), OverheadBreakdownEnabled: boolPtr(true),
			}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Cleanup() })
			p.UpstreamRequestsTotal.WithLabelValues(virtualKeyLabelValues(p, "vk-2")...).Inc()

			paused, resume := make(chan struct{}), make(chan struct{})
			var pause, unpause sync.Once
			release := func() { unpause.Do(func() { close(resume) }) }
			t.Cleanup(release) // runs before the plugin's Cleanup, which waits for the writer
			for _, g := range p.virtualKeyGroups {
				hash := g.hash
				g.hash = func(seed maphash.Seed, head, tail []string) uint64 {
					pause.Do(func() { close(paused) })
					<-resume
					return hash(seed, head, tail)
				}
			}
			// With an hour's interval the only pushes are the initial one and Cleanup's.
			if err := p.EnablePushGateway(&PushGatewayConfig{PushGatewayURL: schemas.NewSecretVar(gateway.URL), PushInterval: 3600}); err != nil {
				t.Fatal(err)
			}
			waitFor("the initial push", func() bool { return len(pushes()) == 1 })

			written := make(chan struct{})
			go func() {
				defer close(written)
				writer.write(t, p)
			}()
			select {
			case <-paused:
			case <-time.After(10 * time.Second):
				t.Fatal("the writer never reached its write")
			}
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				if err := p.Cleanup(); err != nil {
					t.Error(err)
				}
			}()
			waitFor("Cleanup to begin", p.observationsClosed)
			if err := store.Refresh(context.Background(), []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "vk-1", Remove: true}}); err != nil {
				t.Fatal(err)
			}
			// A Cleanup that does not wait for the writer stops the delete worker within this time.
			select {
			case <-p.virtualKeyDeleteStop:
				t.Error("Cleanup stopped the delete worker before the admitted writer finished")
			case <-time.After(100 * time.Millisecond):
			}

			release()
			<-written
			select {
			case <-returned:
			case <-time.After(10 * time.Second):
				t.Fatal("Cleanup did not return after the writer finished")
			}
			for _, series := range metricLabels(t, p, writer.family) {
				if series["virtual_key_id"] == "vk-1" {
					t.Errorf("the removed key's series survived Cleanup in %s", writer.family)
				}
			}
			got := pushes()
			if len(got) != 2 {
				t.Fatalf("pushes = %d, want the initial and the final one", len(got))
			}
			if bytes.Contains(got[1], []byte("vk-1")) || !bytes.Contains(got[1], []byte("vk-2")) {
				t.Error("the final push should carry the live key's series only")
			}
		})
	}
}

// After Cleanup a synchronous writer records nothing when there is a virtual key store, even for a
// live key. Without one it records as it did before Cleanup.
func TestSynchronousWritersRefusedAfterCleanup(t *testing.T) {
	for _, writer := range synchronousWriters() {
		for _, withStore := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/store=%v", writer.name, withStore), func(t *testing.T) {
				cfg := &Config{VirtualKeyLabelsEnabled: boolPtr(true), OverheadBreakdownEnabled: boolPtr(true)}
				if withStore {
					cfg.VirtualKeys = virtualKeyStore(t, "vk-1").Collections.VirtualKeys
				}
				p, err := Init(cfg, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = p.Cleanup() })
				writer.write(t, p)
				if got := histogramSampleCount(t, p.registry, writer.family); got != 1 {
					t.Fatalf("samples before Cleanup = %d, want 1", got)
				}
				if err := p.Cleanup(); err != nil {
					t.Fatal(err)
				}
				writer.write(t, p)
				want := uint64(2)
				if withStore {
					want = 1
				}
				if got := histogramSampleCount(t, p.registry, writer.family); got != want {
					t.Fatalf("samples after Cleanup = %d, want %d", got, want)
				}
			})
		}
	}
}

// Without a virtual key store Cleanup still closes admission, and a refused PostLLMHook publishes
// neither the transport overhead labels nor the breakdown handoff.
func TestPostLLMHookRefusedAfterCleanupPublishesNothing(t *testing.T) {
	// The bubble lets synctest.Wait return only once every goroutine is blocked or gone, so a
	// detached metrics worker the refused hook wrongly started would have recorded by then.
	synctest.Test(t, func(t *testing.T) {
		testPostLLMHookRefusedAfterCleanup(t)
	})
}

func testPostLLMHookRefusedAfterCleanup(t *testing.T) {
	p, err := Init(&Config{OverheadBreakdownEnabled: boolPtr(true)}, nil, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Cleanup(); err != nil {
		t.Fatal(err)
	}
	slot := &overheadSlot{}
	requestCtx := newHookContext(schemas.ChatCompletionRequest)
	defer requestCtx.Cancel() // ends the context's watcher goroutine, which would outlive the bubble
	requestCtx.SetValue(overheadSlotKey, slot)
	requestCtx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
	response := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	response.PopulateExtraFields(schemas.ChatCompletionRequest, schemas.OpenAI, "mock", "mock")
	if _, _, err := p.PostLLMHook(requestCtx, response, nil); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	if slot.capture.Load() != nil {
		t.Error("a refused hook published transport overhead labels")
	}
	if _, ok := p.pendingOverheadLabels.Load("trace-1"); ok {
		t.Error("a refused hook stored a breakdown handoff")
	}
	if got := counterTotal(t, p.registry, "bifrost_upstream_requests_total"); got != 0 {
		t.Errorf("a refused hook recorded %v requests", got)
	}
}
