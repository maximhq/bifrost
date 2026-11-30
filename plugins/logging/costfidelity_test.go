package logging

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin cost recomputation to the cost computed live at request time.
//
// The bug they guard against: calculateCostForLog rebuilds a BifrostResponse from a
// log row, and every pricing input the row fails to carry silently changes the
// price. The worst case is the cache breakdown — PromptTokens is normalized to be
// inclusive of the cache buckets (see the Anthropic chat mapping) and computeTextCost
// subtracts them back out, so losing the breakdown reprices every cached token at the
// full input rate. On a 70%-cache-read request that is a ~2.5x overbill; at 85% it is
// ~4.3x. A user hit ~3x in production.
//
// Every assertion here compares against live pricing on an equivalent response rather
// than merely checking cost > 0. A `> 0` assertion is exactly what let the drift ship.

const costEpsilon = 1e-12

func assertCostsEqual(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > costEpsilon {
		t.Fatalf("%s: recomputed cost = %.12f, live cost = %.12f (ratio %.4fx)", label, got, want, got/want)
	}
}

func newCostFidelityPlugin(t *testing.T) *LoggerPlugin {
	t.Helper()
	return &LoggerPlugin{
		store:          newTestStore(t),
		pricingManager: newTestPricingManager(t),
		logger:         testLogger{},
	}
}

// liveCost prices a response the way the PostHook does at request time.
func liveCost(t *testing.T, plugin *LoggerPlugin, resp *schemas.BifrostResponse, provider string) float64 {
	t.Helper()
	scopes := modelcatalog.PricingLookupScopes{Provider: provider}
	return plugin.pricingManager.CalculateCost(resp, &scopes)
}

// TestCalculateCostForLogMatchesLiveForCachedRequest is the regression test for the
// reported ~3x inflation. A 100k-token Anthropic prompt that is 70% cache read and
// 10% cache write must reprice to the same number it was billed at live.
func TestCalculateCostForLogMatchesLiveForCachedRequest(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	const (
		promptTokens      = 100_000
		cachedReadTokens  = 70_000
		cachedWriteTokens = 10_000
		completionTokens  = 500
	)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  cachedReadTokens,
			CachedWriteTokens: cachedWriteTokens,
		},
	}

	want := liveCost(t, plugin, &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{
					Provider: schemas.Anthropic,
					Model:    "claude-sonnet-4-20250514",
				},
			},
		},
	}, string(schemas.Anthropic))
	if want <= 0 {
		t.Fatalf("live cost must be positive for the comparison to mean anything, got %v", want)
	}

	entry := &logstore.Log{
		ID:               "req-cache-parity",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.Anthropic),
		Model:            "claude-sonnet-4-20250514",
		Status:           "success",
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
		CachedReadTokens: cachedReadTokens,
		TokenUsageParsed: usage,
	}

	got, err := plugin.calculateCostForLog(entry)
	if err != nil {
		t.Fatalf("calculateCostForLog() error = %v", err)
	}
	assertCostsEqual(t, "cached chat request", got, want)

	// Guard the magnitude of the original defect explicitly: pricing the same token
	// count with no cache breakdown must be dramatically more expensive, so this test
	// would have failed loudly against the old code rather than passing on a
	// coincidence.
	noBreakdown := liveCost(t, plugin, &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{
				PromptTokens:     promptTokens,
				CompletionTokens: completionTokens,
				TotalTokens:      promptTokens + completionTokens,
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{
					Provider: schemas.Anthropic,
					Model:    "claude-sonnet-4-20250514",
				},
			},
		},
	}, string(schemas.Anthropic))
	if noBreakdown <= want*1.5 {
		t.Fatalf("expected a cache-blind price to be far higher than the correct one; correct=%.12f blind=%.12f", want, noBreakdown)
	}
}

// TestCalculateCostForLogRefusesDegradedUsage covers the hybrid-store case that
// produced the production overbill: token_usage is offloaded to object storage, so
// DeserializeFields rebuilds a stub from the denormalized columns. Pricing that stub
// is what inflated the cost, so recomputation must refuse it and report an error the
// job can count as unpriceable.
func TestCalculateCostForLogRefusesDegradedUsage(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	// Mimic a row read back from a store that offloaded its payload: the token_usage
	// column is blank but the denormalized counters survive.
	entry := &logstore.Log{
		ID:               "req-degraded",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.Anthropic),
		Model:            "claude-sonnet-4-20250514",
		Status:           "success",
		HasObject:        true,
		TokenUsage:       "",
		PromptTokens:     100_000,
		CompletionTokens: 500,
		TotalTokens:      100_500,
		CachedReadTokens: 70_000,
	}
	if err := entry.DeserializeFields(); err != nil {
		t.Fatalf("DeserializeFields() error = %v", err)
	}
	if !entry.IsUsageDegraded() {
		t.Fatal("expected the column rebuild to mark usage as degraded")
	}

	if _, err := plugin.calculateCostForLog(entry); !errors.Is(err, errPricingInputsUnavailable) {
		t.Fatalf("expected errPricingInputsUnavailable, got %v", err)
	}
}

// TestCalculateCostForLogPricesDegradedDirectCacheHitAsZero pins the ordering of the two
// gates in calculateCostForLog.
//
// A direct cache hit was served without an LLM call, so calculateCostWithCache returns
// zero without reading usage at all — the token breakdown is irrelevant to the price.
// Refusing such a row for degraded usage would leave its cost nil forever, and because
// MissingCostOnly matches on cost <= 0 every later pass would fetch and reject it again.
// The zero must be recorded instead, which is terminal.
func TestCalculateCostForLogPricesDegradedDirectCacheHitAsZero(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	// Same offloaded-row shape as TestCalculateCostForLogRefusesDegradedUsage, plus the
	// cache_debug column. cache_debug is denormalized in the DB, so it survives on rows
	// whose token_usage payload does not.
	entry := &logstore.Log{
		ID:               "req-degraded-direct-hit",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.Anthropic),
		Model:            "claude-sonnet-4-20250514",
		Status:           "success",
		HasObject:        true,
		TokenUsage:       "",
		PromptTokens:     100_000,
		CompletionTokens: 500,
		TotalTokens:      100_500,
		CachedReadTokens: 70_000,
		CacheDebug:       `{"cache_hit":true,"hit_type":"direct"}`,
	}
	require.NoError(t, entry.DeserializeFields())
	require.True(t, entry.IsUsageDegraded(),
		"the fixture must actually be degraded or this test proves nothing")

	cost, err := plugin.calculateCostForLog(entry)
	require.NoError(t, err, "a provably-free row must not be reported unpriceable")
	assert.Zero(t, cost)
}

// TestDeserializeFieldsClearsDegradedFlagAfterHydration checks the hybrid hydration
// ordering: AfterFind builds the stub while token_usage is still blank, then hydration
// fills the column and re-deserializes. If the flag survived that, billing would skip
// rows it can now price correctly.
func TestDeserializeFieldsClearsDegradedFlagAfterHydration(t *testing.T) {
	entry := &logstore.Log{
		ID:               "req-hydrated",
		Timestamp:        time.Now().UTC(),
		PromptTokens:     100_000,
		CompletionTokens: 500,
		TotalTokens:      100_500,
		CachedReadTokens: 70_000,
	}
	if err := entry.DeserializeFields(); err != nil {
		t.Fatalf("first DeserializeFields() error = %v", err)
	}
	if !entry.IsUsageDegraded() {
		t.Fatal("expected degraded usage before hydration")
	}

	// Hydration writes the serialized column, then re-deserializes.
	entry.TokenUsage = `{"prompt_tokens":100000,"completion_tokens":500,"total_tokens":100500,` +
		`"prompt_tokens_details":{"cached_read_tokens":70000,"cached_write_tokens":10000}}`
	if err := entry.DeserializeFields(); err != nil {
		t.Fatalf("second DeserializeFields() error = %v", err)
	}
	if entry.IsUsageDegraded() {
		t.Fatal("expected the degraded flag to clear once a real payload parsed")
	}
	if entry.TokenUsageParsed.PromptTokensDetails.CachedWriteTokens != 10_000 {
		t.Fatalf("expected hydrated cache-write detail, got %+v", entry.TokenUsageParsed.PromptTokensDetails)
	}
}

// TestCalculateCostForLogPreservesServedTier pins the store-independent tier leak: the
// Log table had no service_tier column and BifrostLLMUsage tags Speed/InferenceGeo
// `json:"-"`, so recomputation priced every row at standard rates. On OpenAI that
// silently moved priority traffic onto the cheaper standard rate.
func TestCalculateCostForLogPreservesServedTier(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	const promptTokens, completionTokens = 1_000, 200
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
	}
	priority := schemas.BifrostServiceTierPriority

	want := liveCost(t, plugin, &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage:       usage,
			ServiceTier: &priority,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"},
			},
		},
	}, string(schemas.OpenAI))

	standard := liveCost(t, plugin, &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"},
			},
		},
	}, string(schemas.OpenAI))
	if math.Abs(want-standard) <= costEpsilon {
		t.Skip("test datasheet has no distinct priority rate for gpt-4o; tier parity is unobservable")
	}

	tier := string(schemas.BifrostServiceTierPriority)
	entry := &logstore.Log{
		ID:               "req-tier-parity",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.OpenAI),
		Model:            "gpt-4o",
		Status:           "success",
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
		ServiceTier:      &tier,
		TokenUsageParsed: usage,
	}

	got, err := plugin.calculateCostForLog(entry)
	if err != nil {
		t.Fatalf("calculateCostForLog() error = %v", err)
	}
	assertCostsEqual(t, "priority-tier chat request", got, want)
}

// TestApplyServedTierToEntryRecordsResponseAndUsageSources checks both capture paths.
// Non-streaming responses carry the tier on the response envelope; the streaming
// accumulator has no envelope, so Speed/InferenceGeo must be read off the usage struct
// (which is why the provider populates them there).
func TestApplyServedTierToEntryRecordsResponseAndUsageSources(t *testing.T) {
	flex := schemas.BifrostServiceTierFlex

	t.Run("from response envelope", func(t *testing.T) {
		entry := &logstore.Log{}
		applyServedTierToEntry(entry, &schemas.BifrostResponse{
			ChatResponse: &schemas.BifrostChatResponse{ServiceTier: &flex},
		}, nil)
		if entry.ServiceTier == nil || *entry.ServiceTier != "flex" {
			t.Fatalf("expected service_tier flex, got %v", entry.ServiceTier)
		}
	})

	t.Run("from usage on the streaming path", func(t *testing.T) {
		entry := &logstore.Log{}
		applyServedTierToEntry(entry, nil, &schemas.BifrostLLMUsage{
			Speed:        new("fast"),
			InferenceGeo: new("us"),
		})
		if entry.Speed == nil || *entry.Speed != "fast" {
			t.Fatalf("expected speed fast, got %v", entry.Speed)
		}
		if entry.InferenceGeo == nil || *entry.InferenceGeo != "us" {
			t.Fatalf("expected inference_geo us, got %v", entry.InferenceGeo)
		}
	})

	t.Run("from passthrough usage", func(t *testing.T) {
		entry := &logstore.Log{}
		applyServedTierToEntry(entry, &schemas.BifrostResponse{
			PassthroughResponse: &schemas.BifrostPassthroughResponse{
				PassthroughUsage: &schemas.BifrostPassthroughUsage{ServiceTier: &flex},
			},
		}, nil)
		if entry.ServiceTier == nil || *entry.ServiceTier != "flex" {
			t.Fatalf("expected service_tier flex, got %v", entry.ServiceTier)
		}
	})

	t.Run("a later usage-only chunk does not blank an established tier", func(t *testing.T) {
		entry := &logstore.Log{}
		applyServedTierToEntry(entry, &schemas.BifrostResponse{
			ChatResponse: &schemas.BifrostChatResponse{ServiceTier: &flex},
		}, nil)
		applyServedTierToEntry(entry, nil, &schemas.BifrostLLMUsage{})
		if entry.ServiceTier == nil || *entry.ServiceTier != "flex" {
			t.Fatalf("expected service_tier to survive a tier-less update, got %v", entry.ServiceTier)
		}
	})
}

// TestStreamingServiceTierSurvivesAccumulatorHandoff covers the streaming leak: the
// accumulator resolves the served tier across chunks, but it then crosses the tracer
// boundary as a schemas.StreamAccumulatorResult. That struct carried no ServiceTier
// field, so every streamed row logged an empty service_tier and repriced at standard
// rates — the same class of mis-billing #5669 fixed for non-streamed rows.
func TestStreamingServiceTierSurvivesAccumulatorHandoff(t *testing.T) {
	priority := schemas.BifrostServiceTierPriority

	processed := convertToProcessedStreamResponse(&schemas.StreamAccumulatorResult{
		RequestID:      "req-stream-tier",
		RequestedModel: "gpt-4o",
		ResolvedModel:  "gpt-4o",
		Provider:       schemas.OpenAI,
		Status:         "success",
		ServiceTier:    &priority,
		TokenUsage:     &schemas.BifrostLLMUsage{TotalTokens: 1},
	}, schemas.ChatCompletionStreamRequest)
	if processed == nil || processed.Data == nil {
		t.Fatal("expected a processed stream response with data")
	}
	if processed.Data.ServiceTier == nil || *processed.Data.ServiceTier != schemas.BifrostServiceTierPriority {
		t.Fatalf("expected priority tier to survive the conversion, got %v", processed.Data.ServiceTier)
	}

	entry := &logstore.Log{}
	(&LoggerPlugin{}).applyStreamingOutputToEntry(entry, processed, false, false)
	if entry.ServiceTier == nil || *entry.ServiceTier != "priority" {
		t.Fatalf("expected service_tier priority on the log entry, got %v", entry.ServiceTier)
	}
}

// TestCalculateCostForLogPricesOneHourCacheWrites covers the Responses-path leak:
// CachedWriteTokenDetails was dropped in the conversion, so 1h cache writes billed at
// the cheaper 5m rate.
func TestCalculateCostForLogPricesOneHourCacheWrites(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	const promptTokens, cachedWriteTokens, completionTokens = 20_000, 20_000, 100
	details := &schemas.ChatPromptTokensDetails{
		CachedWriteTokens: cachedWriteTokens,
		CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
			CachedWriteTokens1h: cachedWriteTokens,
		},
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:        promptTokens,
		CompletionTokens:    completionTokens,
		TotalTokens:         promptTokens + completionTokens,
		PromptTokensDetails: details,
	}

	want := liveCost(t, plugin, &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-sonnet-4-20250514"},
			},
		},
	}, string(schemas.Anthropic))

	fiveMinuteOnly := liveCost(t, plugin, &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{
				PromptTokens:        promptTokens,
				CompletionTokens:    completionTokens,
				TotalTokens:         promptTokens + completionTokens,
				PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedWriteTokens: cachedWriteTokens},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-sonnet-4-20250514"},
			},
		},
	}, string(schemas.Anthropic))
	if math.Abs(want-fiveMinuteOnly) <= costEpsilon {
		t.Fatal("test datasheet must price 1h cache writes differently from 5m for this test to mean anything")
	}

	entry := &logstore.Log{
		ID:               "req-1h-cache",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ResponsesRequest),
		Provider:         string(schemas.Anthropic),
		Model:            "claude-sonnet-4-20250514",
		Status:           "success",
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
		TokenUsageParsed: usage,
	}

	got, err := plugin.calculateCostForLog(entry)
	if err != nil {
		t.Fatalf("calculateCostForLog() error = %v", err)
	}
	assertCostsEqual(t, "1h cache-write responses request", got, want)
}

// TestCalculateCostForLogUsesServerSideFallbackModel covers the routing leak.
// resolvePricing ranks ServerSideFallbackModel ahead of every other candidate because
// the tokens belong to the model that actually ran, but recomputation never put it on
// RoutingInfo — so a fallback-served turn was priced at the requested model's rates.
func TestCalculateCostForLogUsesServerSideFallbackModel(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	const promptTokens, completionTokens = 1_000, 200
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
	}

	// The row was requested as gpt-4o but Anthropic-style server-side fallback served
	// a different model; pricing must follow the serving model.
	served := "gpt-4o-mini"
	want := liveCost(t, plugin, &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{
					Provider:                schemas.OpenAI,
					Model:                   "gpt-4o",
					ServerSideFallbackModel: &served,
				},
			},
		},
	}, string(schemas.OpenAI))

	requestedModelCost := liveCost(t, plugin, &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"},
			},
		},
	}, string(schemas.OpenAI))
	if math.Abs(want-requestedModelCost) <= costEpsilon {
		t.Fatal("gpt-4o and gpt-4o-mini must price differently for this test to mean anything")
	}

	entry := &logstore.Log{
		ID:                      "req-ssf",
		Timestamp:               time.Now().UTC(),
		Object:                  string(schemas.ChatCompletionRequest),
		Provider:                string(schemas.OpenAI),
		Model:                   "gpt-4o",
		Status:                  "success",
		ServerSideFallbackModel: &served,
		PromptTokens:            promptTokens,
		CompletionTokens:        completionTokens,
		TotalTokens:             promptTokens + completionTokens,
		TokenUsageParsed:        usage,
	}

	got, err := plugin.calculateCostForLog(entry)
	if err != nil {
		t.Fatalf("calculateCostForLog() error = %v", err)
	}
	assertCostsEqual(t, "server-side-fallback-served request", got, want)
}

// TestRecalculateCostsCountsUnpriceableSeparately checks the job-level accounting: a
// row whose pricing inputs cannot be recovered must be left untouched and reported as
// unpriceable, not merged into the ordinary skip count. Writing a wrong number is the
// failure mode this whole change exists to prevent, so the count has to be visible.
func TestRecalculateCostsCountsUnpriceableSeparately(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	store := plugin.store
	ctx := context.Background()

	now := time.Now().UTC()

	// Priceable row.
	if err := store.Create(ctx, testRecalculateCostLog("req-priceable", now, 100, 50)); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	// Row that looks offloaded: denormalized counters but no token_usage payload.
	if err := store.Create(ctx, &logstore.Log{
		ID:               "req-unpriceable",
		Timestamp:        now.Add(time.Second),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.Anthropic),
		Model:            "claude-sonnet-4-20250514",
		Status:           "success",
		HasObject:        true,
		PromptTokens:     100_000,
		CompletionTokens: 500,
		TotalTokens:      100_500,
		CachedReadTokens: 70_000,
	}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	result, err := plugin.RecalculateCosts(ctx, logstore.SearchFilters{}, 10)
	if err != nil {
		t.Fatalf("RecalculateCosts() error = %v", err)
	}
	if result.Updated != 1 {
		t.Fatalf("expected exactly the priceable row to update, got %+v", result)
	}
	if result.Unpriceable != 1 {
		t.Fatalf("expected 1 unpriceable row, got %+v", result)
	}

	unpriceable, err := store.FindByID(ctx, "req-unpriceable")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if unpriceable.Cost != nil {
		t.Fatalf("expected an unpriceable row to keep a nil cost rather than a wrong one, got %v", *unpriceable.Cost)
	}
}

// legacyOffloadedStore emulates rows written while token_usage was offloaded to object
// storage: the DB row carries only the denormalized counters, and the real payload comes
// back through HydrateBillingChunk. This is the shape that produced the ~3x overbill.
//
// plugins/logging cannot build a real HybridLogStore — newHybridLogStore and the
// in-memory object store are unexported, and the only real backends are s3/gcs — so the
// store contract is emulated here and the genuine hydration is covered by
// TestHybrid_SearchLogsForBillingHydratesCacheBreakdown in the logstore package.
type legacyOffloadedStore struct {
	logstore.LogStore
	rows     []logstore.Log
	payloads map[string]string // id -> the real token_usage JSON, as if held in S3
	costs    map[string]float64
	fetches  int
	// missing marks IDs whose object cannot be fetched, so the row stays degraded.
	missing    map[string]struct{}
	backfilled map[string]logstore.BillingPayloadBackfill
}

func (s *legacyOffloadedStore) SearchLogsForBilling(_ context.Context, _ logstore.SearchFilters, _ logstore.PaginationOptions) (*logstore.SearchResult, error) {
	page := make([]logstore.Log, len(s.rows))
	copy(page, s.rows)
	for i := range page {
		// AfterFind runs on a real store; here it is explicit. With token_usage blank
		// this builds the lossy stub and marks the row degraded.
		if err := page[i].DeserializeFields(); err != nil {
			return nil, err
		}
	}
	return &logstore.SearchResult{
		Logs:  page,
		Stats: logstore.SearchStats{TotalRequests: int64(len(page))},
	}, nil
}

// SearchLogs backs the count-only "how many still have no cost" query the recalc runs
// after its loop. It deliberately uses the cheap list projection there, so this needs
// to serve Stats.TotalRequests and nothing more.
func (s *legacyOffloadedStore) SearchLogs(_ context.Context, f logstore.SearchFilters, _ logstore.PaginationOptions) (*logstore.SearchResult, error) {
	var remaining int64
	for _, r := range s.rows {
		if f.MissingCostOnly && s.costs[r.ID] > 0 {
			continue
		}
		remaining++
	}
	return &logstore.SearchResult{Stats: logstore.SearchStats{TotalRequests: remaining}}, nil
}

func (s *legacyOffloadedStore) HydrateBillingChunk(_ context.Context, logs []*logstore.Log) (logstore.BillingHydrationResult, error) {
	var result logstore.BillingHydrationResult
	for _, l := range logs {
		// Mirrors the real gate: a row that already carries its usage needs no fetch.
		if l == nil || !l.HasObject || l.TokenUsage != "" {
			continue
		}
		if _, gone := s.missing[l.ID]; gone {
			result.Unpriceable = append(result.Unpriceable, l.ID)
			continue
		}
		s.fetches++
		l.TokenUsage = s.payloads[l.ID]
		if err := l.DeserializeFields(); err != nil {
			return result, err
		}
		result.Hydrated = append(result.Hydrated, l.ID)
	}
	return result, nil
}

func (s *legacyOffloadedStore) BulkUpdateCost(_ context.Context, updates map[string]logstore.CostUpdate) error {
	for id, c := range updates {
		s.costs[id] = c.Total
	}
	return nil
}

// BulkBackfillBillingPayloads records the write-back so a test can assert that a
// recovered payload lands in the row, making the next recompute fetch-free.
func (s *legacyOffloadedStore) BulkBackfillBillingPayloads(_ context.Context, updates map[string]logstore.BillingPayloadBackfill) error {
	if s.backfilled == nil {
		s.backfilled = map[string]logstore.BillingPayloadBackfill{}
	}
	for id, b := range updates {
		s.backfilled[id] = b
		// Mirror what the DB would now hold, so a second pass sees the backfilled row.
		for i := range s.rows {
			if s.rows[i].ID == id {
				s.rows[i].TokenUsage = b.TokenUsage
				s.rows[i].CacheDebug = b.CacheDebug
			}
		}
	}
	return nil
}

func TestPriceLogsInChunksBackfillsContentHiddenPricingData(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 10,
		TotalTokens:      110,
	}
	serialized := &logstore.Log{TokenUsageParsed: usage}
	require.NoError(t, serialized.SerializeFields())

	batch := []logstore.Log{{
		ID:               "hidden-retained",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.OpenAI),
		Model:            "gpt-4o",
		Status:           "success",
		HasObject:        true,
		ContentHidden:    true,
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
	}}
	require.NoError(t, batch[0].DeserializeFields())

	store := &legacyOffloadedStore{
		payloads: map[string]string{"hidden-retained": serialized.TokenUsage},
		costs:    map[string]float64{},
		missing:  map[string]struct{}{},
	}
	plugin.store = store

	outcomes, err := plugin.priceLogsInChunks(context.Background(), batch)
	require.NoError(t, err)
	require.Len(t, outcomes, 1)
	require.NoError(t, outcomes[0].err)
	require.Positive(t, outcomes[0].cost)
	require.Contains(t, store.backfilled, "hidden-retained")
	require.Equal(t, serialized.TokenUsage, store.backfilled["hidden-retained"].TokenUsage,
		"pricing metadata belongs in log_store even when content is hidden")
	require.Empty(t, batch[0].TokenUsage, "hydrated payload must be released after pricing")
}

// TestRecalculateCostsOnLegacyOffloadedRowMatchesLiveCost is the end-to-end regression
// test for the reported bug: a cache-heavy row whose token_usage lives only in object
// storage must reprice to exactly what it was billed live, not to the ~3x that pricing
// the denormalized stub produces.
func TestRecalculateCostsOnLegacyOffloadedRowMatchesLiveCost(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	const (
		promptTokens      = 100_000
		cachedReadTokens  = 70_000
		cachedWriteTokens = 10_000
		completionTokens  = 500
	)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  cachedReadTokens,
			CachedWriteTokens: cachedWriteTokens,
		},
	}

	want := liveCost(t, plugin, &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-sonnet-4-20250514"},
			},
		},
	}, string(schemas.Anthropic))
	require.Greater(t, want, 0.0, "live cost must be positive for the comparison to mean anything")

	// Serialize once to get the payload S3 would hold and the counters the DB keeps.
	serialized := &logstore.Log{TokenUsageParsed: usage}
	require.NoError(t, serialized.SerializeFields())

	row := logstore.Log{
		ID:               "legacy-offloaded",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.Anthropic),
		Model:            "claude-sonnet-4-20250514",
		Status:           "success",
		HasObject:        true,
		TokenUsage:       "", // blanked at write time; the payload is in object storage
		PromptTokens:     serialized.PromptTokens,
		CompletionTokens: serialized.CompletionTokens,
		TotalTokens:      serialized.TotalTokens,
		CachedReadTokens: serialized.CachedReadTokens,
	}

	store := &legacyOffloadedStore{
		rows:     []logstore.Log{row},
		payloads: map[string]string{"legacy-offloaded": serialized.TokenUsage},
		costs:    map[string]float64{},
		missing:  map[string]struct{}{},
	}
	plugin.store = store

	result, err := plugin.RecalculateCosts(context.Background(), logstore.SearchFilters{}, 10)
	require.NoError(t, err)
	require.Equal(t, 1, result.Updated, "the row must be repriced, not skipped: %+v", result)
	require.Zero(t, result.Unpriceable)
	require.Equal(t, 1, store.fetches, "the offloaded payload must be fetched exactly once")

	assertCostsEqual(t, "legacy offloaded cache-heavy row", store.costs["legacy-offloaded"], want)

	priceUsage := func(u *schemas.BifrostLLMUsage) float64 {
		return liveCost(t, plugin, &schemas.BifrostResponse{
			ChatResponse: &schemas.BifrostChatResponse{
				Usage: u,
				ExtraFields: schemas.BifrostResponseExtraFields{
					RequestType: schemas.ChatCompletionRequest,
					RoutingInfo: schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-sonnet-4-20250514"},
				},
			},
		}, string(schemas.Anthropic))
	}

	// Prove hydration is load-bearing: the stub the row arrives with prices to a
	// different number, so skipping the fetch would mis-bill.
	//
	// Note the direction. Now that cached_read_tokens is in the projection the stub
	// keeps the large cheap bucket and loses only the cache-write total, so it
	// *under*-bills by the write-rate delta. That is a much smaller error than the
	// reported one — which is the point of the assertion below it.
	stub := row
	require.NoError(t, stub.DeserializeFields())
	require.True(t, stub.IsUsageDegraded())
	stubCost := priceUsage(stub.TokenUsageParsed)
	require.Greater(t, math.Abs(stubCost-want), costEpsilon,
		"pricing the un-hydrated stub must differ from the true cost, or hydration would be pointless")

	// And reproduce the reported ~3x: that required NO cache detail at all, which is
	// what the old projection produced by never selecting cached_read_tokens. Cache
	// reads are the biggest bucket at a tenth of the input rate, so losing them is
	// what turned a mis-bill into a multiple.
	cacheBlind := priceUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
	})
	require.Greater(t, cacheBlind, want*1.5,
		"a fully cache-blind price should be a multiple of the true cost; that gap is the reported bug")
}

// TestRecalculateCostsLeavesUnfetchableLegacyRowAlone covers the other half: when the
// object cannot be read, the row must keep its existing cost rather than be repriced
// from the stub.
func TestRecalculateCostsLeavesUnfetchableLegacyRowAlone(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	row := logstore.Log{
		ID:               "legacy-lost",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.Anthropic),
		Model:            "claude-sonnet-4-20250514",
		Status:           "success",
		HasObject:        true,
		PromptTokens:     100_000,
		CompletionTokens: 500,
		TotalTokens:      100_500,
		CachedReadTokens: 70_000,
	}
	store := &legacyOffloadedStore{
		rows:     []logstore.Log{row},
		payloads: map[string]string{},
		costs:    map[string]float64{},
		missing:  map[string]struct{}{"legacy-lost": {}},
	}
	plugin.store = store

	result, err := plugin.RecalculateCosts(context.Background(), logstore.SearchFilters{}, 10)
	require.NoError(t, err)
	assert.Zero(t, result.Updated, "an unfetchable row must not be repriced from the stub")
	assert.Equal(t, 1, result.Unpriceable)
	assert.Empty(t, store.costs, "no cost may be written for a row we cannot price")
}

// TestRecalculateCostsRecordsZeroForUnfetchableDirectCacheHit covers the second place a
// row can be rejected before pricing: the hydration blocklist in priceLogsInChunks,
// which short-circuits before calculateCostForLog ever runs.
//
// A direct cache hit stays provably free even when its object is gone, because hit_type
// lives in the cache_debug DB column rather than the offloaded payload. Without the
// known-zero check in that branch the row is counted unpriceable and left with a nil
// cost, so every MissingCostOnly pass reattempts the same dead fetch forever.
func TestRecalculateCostsRecordsZeroForUnfetchableDirectCacheHit(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	row := logstore.Log{
		ID:               "legacy-lost-hit",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.Anthropic),
		Model:            "claude-sonnet-4-20250514",
		Status:           "success",
		HasObject:        true,
		PromptTokens:     100_000,
		CompletionTokens: 500,
		TotalTokens:      100_500,
		CachedReadTokens: 70_000,
		CacheDebug:       `{"cache_hit":true,"hit_type":"direct"}`,
	}
	store := &legacyOffloadedStore{
		rows:     []logstore.Log{row},
		payloads: map[string]string{},
		costs:    map[string]float64{},
		missing:  map[string]struct{}{"legacy-lost-hit": {}},
	}
	plugin.store = store

	result, err := plugin.RecalculateCosts(context.Background(), logstore.SearchFilters{}, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Updated, "a provably-free row must be closed out, not left unpriced")
	assert.Zero(t, result.Unpriceable, "cost is knowable here, so the row is not unpriceable")
	cost, ok := store.costs["legacy-lost-hit"]
	require.True(t, ok, "the zero must actually be written so MissingCostOnly stops revisiting")
	assert.Zero(t, cost)
}

// TestRecalculateCostsBackfillsRecoveredUsageSoSecondRunSkipsObjectStore is the payoff
// of the write-back: recompute is self-healing.
//
// The first pass over a window pays one object fetch per offloaded row and writes the
// small pricing inputs into the row. Every pass after it reads them from the database,
// so the object store is not touched at all — and the cost comes out identical.
func TestRecalculateCostsBackfillsRecoveredUsageSoSecondRunSkipsObjectStore(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     100_000,
		CompletionTokens: 500,
		TotalTokens:      100_500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  70_000,
			CachedWriteTokens: 10_000,
		},
	}
	serialized := &logstore.Log{TokenUsageParsed: usage}
	require.NoError(t, serialized.SerializeFields())

	store := &legacyOffloadedStore{
		rows: []logstore.Log{{
			ID:               "backfill-1",
			Timestamp:        time.Now().UTC(),
			Object:           string(schemas.ChatCompletionRequest),
			Provider:         string(schemas.Anthropic),
			Model:            "claude-sonnet-4-20250514",
			Status:           "success",
			HasObject:        true,
			PromptTokens:     serialized.PromptTokens,
			CompletionTokens: serialized.CompletionTokens,
			TotalTokens:      serialized.TotalTokens,
			CachedReadTokens: serialized.CachedReadTokens,
		}},
		payloads: map[string]string{"backfill-1": serialized.TokenUsage},
		costs:    map[string]float64{},
		missing:  map[string]struct{}{},
	}
	plugin.store = store

	first, err := plugin.RecalculateCosts(context.Background(), logstore.SearchFilters{}, 10)
	require.NoError(t, err)
	require.Equal(t, 1, first.Updated)
	require.Equal(t, 1, store.fetches, "the first pass must fetch the offloaded payload")

	// The recovered usage was written back to the row.
	require.Contains(t, store.backfilled, "backfill-1",
		"a fetched payload must be persisted, or every future run refetches it")
	assert.Equal(t, serialized.TokenUsage, store.backfilled["backfill-1"].TokenUsage)

	firstCost := store.costs["backfill-1"]
	require.Greater(t, firstCost, 0.0)

	// Second pass over the same window: same answer, no object store involvement.
	store.costs = map[string]float64{}
	second, err := plugin.RecalculateCosts(context.Background(), logstore.SearchFilters{}, 10)
	require.NoError(t, err)
	require.Equal(t, 1, second.Updated)
	assert.Equal(t, 1, store.fetches,
		"the second pass must be served entirely from the database; fetches should still be 1")
	assertCostsEqual(t, "recompute after backfill", store.costs["backfill-1"], firstCost)
}

// These tests cover calculateBatchAggregateCost and its wiring into
// RecalculateCosts: a batch aggregate row (object=batch_results) spanning more
// than one model has Model="mixed" and one blended token_usage, so the generic
// calculateCostForLog path can never price it — "mixed" has no catalog entry.
// calculateBatchAggregateCost reprices per model_breakdown entry instead, the
// same way settlement originally priced each result item.

// repriceAggregate drives the production seam: RepriceLog asks whichever job kind
// owns the row to recompute it. Returns the cost and the kind's re-serialized
// debug blob, matching the shape the old plugin-local helper returned.
func repriceAggregate(t *testing.T, plugin *LoggerPlugin, entry *logstore.Log) (float64, string, error) {
	t.Helper()
	repriced, err := jobaccounting.RepriceLog(entry, plugin.pricingManager)
	if err != nil {
		return 0, "", err
	}
	if repriced == nil {
		return 0, "", nil
	}
	return repriced.Cost, repriced.DebugJSON, nil
}

// aggregateLogID is the id a real settlement writes, so batchRowRoleOf classifies
// the fixture as the aggregate that owns the bill rather than a /results echo.
func aggregateLogID(provider schemas.ModelProvider, batchID string) string {
	return jobaccounting.AccountingLogID(jobaccounting.ProviderJobKindBatch, provider, batchID)
}

func batchModelBreakdown(promptTokens, completionTokens int) schemas.BatchModelBreakdown {
	return schemas.BatchModelBreakdown{
		RequestCount: 1,
		Usage: schemas.BifrostLLMUsage{
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
		},
	}
}

// TestCalculateBatchAggregateCost_MultiModel prices two models in one row —
// gpt-4o (1.25e-06/5e-06 batch rate) and gpt-4o-mini (7.5e-08/3e-07) in
// testdata/pricing.json. A batch is inherently single-provider (one provider's
// batch API), so both models share the row's Provider; the defaultBatchPricingRatio
// fallback itself is already covered directly at the pricing-engine level
// (TestCalculateCostForUsage_BatchResultsDefaultsToHalfStandardRate) and at the
// settlement level (TestBatchPricing_ClaudeHaiku45_DefaultsToHalfStandardRate) —
// this test's job is the multi-model loop and per-model write-back, not re-proving
// that math. Both models' costs must land in the summed total and in their own
// ModelBreakdown entry.
func TestCalculateBatchAggregateCost_MultiModel(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	entry := &logstore.Log{
		ID:       aggregateLogID(schemas.OpenAI, "batch_multi"),
		Object:   string(schemas.BatchResultsRequest),
		Provider: string(schemas.OpenAI),
		Model:    "mixed",
		BatchDebugParsed: &schemas.BifrostBatchDebug{
			BatchID: "batch_multi",
			Accounting: &schemas.BatchAccountingDebug{
				ModelBreakdowns: map[string]schemas.BatchModelBreakdown{
					"gpt-4o":      batchModelBreakdown(1000, 200),
					"gpt-4o-mini": batchModelBreakdown(500, 100),
				},
			},
		},
	}

	cost, batchDebugJSON, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assert.NotEmpty(t, batchDebugJSON)

	wantGPT4o := 1000*1.25e-06 + 200*5e-06
	wantGPT4oMini := 500*7.5e-08 + 100*3e-07
	assertCostsEqual(t, "batch multi-model total", cost, wantGPT4o+wantGPT4oMini)

	breakdowns := entry.BatchDebugParsed.Accounting.ModelBreakdowns
	require.NotNil(t, breakdowns["gpt-4o"].Cost)
	assertCostsEqual(t, "gpt-4o breakdown cost", *breakdowns["gpt-4o"].Cost, wantGPT4o)
	require.NotNil(t, breakdowns["gpt-4o-mini"].Cost)
	assertCostsEqual(t, "gpt-4o-mini breakdown cost", *breakdowns["gpt-4o-mini"].Cost, wantGPT4oMini)

	// The returned JSON is what gets persisted to batch_debug — it must reflect
	// the same mutated breakdowns, not a stale pre-pricing snapshot.
	var roundTripped schemas.BifrostBatchDebug
	require.NoError(t, sonic.UnmarshalString(batchDebugJSON, &roundTripped))
	require.NotNil(t, roundTripped.Accounting.ModelBreakdowns["gpt-4o"].Cost)
	assertCostsEqual(t, "round-tripped gpt-4o cost", *roundTripped.Accounting.ModelBreakdowns["gpt-4o"].Cost, wantGPT4o)
}

// TestCalculateBatchAggregateCost_PartiallyUnpriced covers a batch where one
// model prices and another has no catalog entry at all (not even a standard
// rate to default from): the total must reflect only the priced model, and the
// unpriced model's breakdown Cost must stay nil rather than being reported as a
// real (and wrong) zero.
func TestCalculateBatchAggregateCost_PartiallyUnpriced(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	entry := &logstore.Log{
		ID:       aggregateLogID(schemas.OpenAI, "batch_partial"),
		Object:   string(schemas.BatchResultsRequest),
		Provider: string(schemas.OpenAI),
		Model:    "mixed",
		BatchDebugParsed: &schemas.BifrostBatchDebug{
			BatchID: "batch_partial",
			Accounting: &schemas.BatchAccountingDebug{
				ModelBreakdowns: map[string]schemas.BatchModelBreakdown{
					"gpt-4o":                batchModelBreakdown(1000, 200),
					"totally-unknown-model": batchModelBreakdown(300, 50),
				},
			},
		},
	}

	cost, _, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assertCostsEqual(t, "partially-unpriced batch total", cost, 1000*1.25e-06+200*5e-06)

	breakdowns := entry.BatchDebugParsed.Accounting.ModelBreakdowns
	require.NotNil(t, breakdowns["gpt-4o"].Cost)
	assert.Nil(t, breakdowns["totally-unknown-model"].Cost,
		"a model with no pricing at all must stay nil, not be reported as free")
}

// TestCalculateBatchAggregateCost_EmbeddingEndpointUsesEmbeddingRates covers the
// modality the row itself cannot express: Object is "batch_results" for every
// batch and normalizes to "chat", so an embeddings batch used to look for chat
// rates on an embedding-only model and could never reprice at all. The endpoint
// settlement recorded in batch_debug is what makes the lookup land.
func TestCalculateBatchAggregateCost_EmbeddingEndpointUsesEmbeddingRates(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	newEntry := func(endpoint string) *logstore.Log {
		return &logstore.Log{
			ID:       aggregateLogID(schemas.OpenAI, "batch_embeddings"),
			Object:   string(schemas.BatchResultsRequest),
			Provider: string(schemas.OpenAI),
			Model:    "text-embedding-3-small",
			BatchDebugParsed: &schemas.BifrostBatchDebug{
				BatchID:  "batch_embeddings",
				Endpoint: endpoint,
				Accounting: &schemas.BatchAccountingDebug{
					ModelBreakdowns: map[string]schemas.BatchModelBreakdown{
						"text-embedding-3-small": batchModelBreakdown(1000, 0),
					},
				},
			},
		}
	}

	cost, _, err := repriceAggregate(t, plugin, newEntry(string(schemas.BatchEndpointEmbeddings)))
	require.NoError(t, err)
	// testdata input_cost_per_token_batches for text-embedding-3-small: 1e-08.
	assertCostsEqual(t, "embeddings batch total", cost, 1000*1e-08)

	// Rows written before the endpoint was persisted keep the old behavior rather
	// than being guessed at — for an embedding-only model that still means unpriceable.
	_, _, err = repriceAggregate(t, plugin, newEntry(""))
	require.ErrorIs(t, err, errPricingInputsUnavailable)
}

// TestCalculateBatchAggregateCost_PartialRepriceMarksIncomplete pins the agreement
// between settlement and recalculation: recovering some of a batch's cost is worth
// persisting, but the total must not present itself as whole while a model is still
// rateless. The flag is the durable record that it under-states.
func TestCalculateBatchAggregateCost_PartialRepriceMarksIncomplete(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	entry := &logstore.Log{
		ID:       aggregateLogID(schemas.OpenAI, "batch_still_partial"),
		Object:   string(schemas.BatchResultsRequest),
		Provider: string(schemas.OpenAI),
		Model:    "mixed",
		BatchDebugParsed: &schemas.BifrostBatchDebug{
			BatchID: "batch_still_partial",
			Accounting: &schemas.BatchAccountingDebug{
				ModelBreakdowns: map[string]schemas.BatchModelBreakdown{
					"gpt-4o":                batchModelBreakdown(1000, 200),
					"totally-unknown-model": batchModelBreakdown(300, 50),
				},
			},
		},
	}

	_, batchDebugJSON, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assert.True(t, entry.BatchDebugParsed.Accounting.Incomplete)

	var roundTripped schemas.BifrostBatchDebug
	require.NoError(t, sonic.UnmarshalString(batchDebugJSON, &roundTripped))
	assert.True(t, roundTripped.Accounting.Incomplete,
		"the flag must survive into the persisted batch_debug, not just the in-memory copy")
}

// TestCalculateBatchAggregateCost_IncompleteIsNeverCleared: the flag can stand for
// usage that is not in ModelBreakdowns at all — rows whose model the provider never
// named, rows lost to parse errors — and repricing the breakdowns that did land says
// nothing about those. A pass that priced everything it can see must not close it.
func TestCalculateBatchAggregateCost_IncompleteIsNeverCleared(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	entry := &logstore.Log{
		ID:       aggregateLogID(schemas.OpenAI, "batch_parse_errors"),
		Object:   string(schemas.BatchResultsRequest),
		Provider: string(schemas.OpenAI),
		Model:    "gpt-4o",
		BatchDebugParsed: &schemas.BifrostBatchDebug{
			BatchID: "batch_parse_errors",
			Accounting: &schemas.BatchAccountingDebug{
				ModelBreakdowns: map[string]schemas.BatchModelBreakdown{
					"gpt-4o": batchModelBreakdown(1000, 200),
				},
				ParseErrorCount: 3,
				Incomplete:      true,
			},
		},
	}

	_, _, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assert.True(t, entry.BatchDebugParsed.Accounting.Incomplete,
		"unparseable rows are gone for good; a successful reprice does not recover them")
	assert.Equal(t, 3, entry.BatchDebugParsed.Accounting.ParseErrorCount)
}

// TestCalculateBatchAggregateCost_AllUnpriced covers a batch where nothing can
// price: it must report errPricingInputsUnavailable, the same sentinel every
// other genuinely-unpriceable row reports, so the recalc job's Unpriceable
// counter (not just Skipped) reflects it.
func TestCalculateBatchAggregateCost_AllUnpriced(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	entry := &logstore.Log{
		ID:       "batch-none",
		Object:   string(schemas.BatchResultsRequest),
		Provider: string(schemas.OpenAI),
		Model:    "totally-unknown-model",
		BatchDebugParsed: &schemas.BifrostBatchDebug{
			BatchID: "batch_none",
			Accounting: &schemas.BatchAccountingDebug{
				ModelBreakdowns: map[string]schemas.BatchModelBreakdown{
					"totally-unknown-model": batchModelBreakdown(300, 50),
				},
			},
		},
	}

	_, _, err := repriceAggregate(t, plugin, entry)
	require.ErrorIs(t, err, errPricingInputsUnavailable)
}

// TestRecalculateCostsReprisesMixedModelBatchRow is the end-to-end regression
// test: a real "mixed"-model batch row, stuck with cost=nil because Model="mixed"
// has no catalog entry, must come out of RecalculateCosts with both the row's
// cost and its batch_debug model_breakdowns correctly populated — not just one
// of the two, which would leave them permanently disagreeing.
func TestRecalculateCostsReprisesMixedModelBatchRow(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	store := plugin.store

	entry := &logstore.Log{
		ID:        jobaccounting.AccountingLogID(jobaccounting.ProviderJobKindBatch, schemas.OpenAI, "batch_e2e_mixed"),
		Timestamp: time.Now().UTC(),
		Object:    string(schemas.BatchResultsRequest),
		Provider:  string(schemas.OpenAI),
		Model:     "mixed",
		Status:    "success",
		Cost:      nil,
		BatchDebugParsed: &schemas.BifrostBatchDebug{
			BatchID: "batch_e2e_mixed",
			Accounting: &schemas.BatchAccountingDebug{
				ModelBreakdowns: map[string]schemas.BatchModelBreakdown{
					"gpt-4o":      batchModelBreakdown(1000, 200),
					"gpt-4o-mini": batchModelBreakdown(500, 100),
				},
			},
		},
	}
	require.NoError(t, store.Create(context.Background(), entry))

	result, err := plugin.RecalculateCosts(context.Background(), logstore.SearchFilters{}, 10)
	require.NoError(t, err)
	require.Equal(t, 1, result.Updated)

	logged, err := store.FindByID(context.Background(), jobaccounting.AccountingLogID(jobaccounting.ProviderJobKindBatch, schemas.OpenAI, "batch_e2e_mixed"))
	require.NoError(t, err)
	require.NotNil(t, logged.Cost)

	wantGPT4o := 1000*1.25e-06 + 200*5e-06
	wantGPT4oMini := 500*7.5e-08 + 100*3e-07
	assertCostsEqual(t, "e2e mixed-model row cost", *logged.Cost, wantGPT4o+wantGPT4oMini)

	require.NotNil(t, logged.BatchDebugParsed)
	require.NotNil(t, logged.BatchDebugParsed.Accounting)
	breakdowns := logged.BatchDebugParsed.Accounting.ModelBreakdowns
	require.NotNil(t, breakdowns["gpt-4o"].Cost)
	assertCostsEqual(t, "e2e gpt-4o breakdown cost", *breakdowns["gpt-4o"].Cost, wantGPT4o)
	require.NotNil(t, breakdowns["gpt-4o-mini"].Cost)
	assertCostsEqual(t, "e2e gpt-4o-mini breakdown cost", *breakdowns["gpt-4o-mini"].Cost, wantGPT4oMini)
}

// test: the background job is the path the /api/logs/recalculate-cost endpoint
// actually runs, and it persisted pages independently of RecalculateCosts. A batch
// aggregate row prices to a scalar total with no breakdown, so the job fed nil to
// CostUpdateFromBreakdown and wrote the resulting zero over an already-correct
// cost — a full recalculation silently zeroed every settled batch in the window.
func TestRunCostRecalcJobDoesNotZeroPricedBatchRow(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	store := plugin.store
	ctx := context.Background()

	wantGPT4o := 1000*1.25e-06 + 200*5e-06
	wantGPT4oMini := 500*7.5e-08 + 100*3e-07
	settledCost := wantGPT4o + wantGPT4oMini

	entry := &logstore.Log{
		ID:        jobaccounting.AccountingLogID(jobaccounting.ProviderJobKindBatch, schemas.OpenAI, "batch_job_priced"),
		Timestamp: time.Now().UTC(),
		Object:    string(schemas.BatchResultsRequest),
		Provider:  string(schemas.OpenAI),
		Model:     "mixed",
		Status:    "success",
		Cost:      &settledCost,
		BatchDebugParsed: &schemas.BifrostBatchDebug{
			BatchID: "batch_job_priced",
			Accounting: &schemas.BatchAccountingDebug{
				ModelBreakdowns: map[string]schemas.BatchModelBreakdown{
					"gpt-4o":      batchModelBreakdown(1000, 200),
					"gpt-4o-mini": batchModelBreakdown(500, 100),
				},
			},
		},
	}
	require.NoError(t, store.Create(ctx, entry))

	// MissingCostOnly=false is the "recalculate everything in this window" scope,
	// which is what visits an already-priced row in the first place.
	metaJSON, err := plugin.BuildCostRecalcJobMeta(ctx, logstore.SearchFilters{}, false)
	require.NoError(t, err)

	finalJSON, err := plugin.RunCostRecalcJob(ctx, metaJSON, func(string) error { return nil })
	require.NoError(t, err)

	var meta CostRecalcJobMeta
	require.NoError(t, sonic.Unmarshal([]byte(finalJSON), &meta))
	require.Equal(t, 1, meta.Updated)

	logged, err := store.FindByID(ctx, jobaccounting.AccountingLogID(jobaccounting.ProviderJobKindBatch, schemas.OpenAI, "batch_job_priced"))
	require.NoError(t, err)
	require.NotNil(t, logged.Cost)
	assertCostsEqual(t, "batch row cost after background recalculation", *logged.Cost, settledCost)

	// The breakdowns must be rewritten alongside the cost, not left behind.
	require.NotNil(t, logged.BatchDebugParsed)
	require.NotNil(t, logged.BatchDebugParsed.Accounting)
	breakdowns := logged.BatchDebugParsed.Accounting.ModelBreakdowns
	require.NotNil(t, breakdowns["gpt-4o"].Cost)
	assertCostsEqual(t, "gpt-4o breakdown cost", *breakdowns["gpt-4o"].Cost, wantGPT4o)
	require.NotNil(t, breakdowns["gpt-4o-mini"].Cost)
	assertCostsEqual(t, "gpt-4o-mini breakdown cost", *breakdowns["gpt-4o-mini"].Cost, wantGPT4oMini)
}

// TestRecalculateCostsDoesNotBillBatchEchoRow is the regression test for a
// recalculation turning one batch into N charges. A repeated /results fetch gets
// its own log row carrying the settled breakdowns and a snapshot cost, and it is
// indistinguishable from the settlement row by object type — so repricing wrote a
// full copy of the batch bill onto every one of them. The echo row must keep a
// NULL cost (it contributes to no total) while the price it displays is refreshed.
func TestRecalculateCostsDoesNotBillBatchEchoRow(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	store := plugin.store
	ctx := context.Background()

	const batchID = "batch_echo"
	aggregateID := jobaccounting.AccountingLogID(jobaccounting.ProviderJobKindBatch, schemas.OpenAI, batchID)
	staleCost := 42.0
	now := time.Now().UTC()

	breakdowns := func() map[string]schemas.BatchModelBreakdown {
		return map[string]schemas.BatchModelBreakdown{"gpt-4o": batchModelBreakdown(1000, 200)}
	}
	wantCost := 1000*1.25e-06 + 200*5e-06

	aggregate := &logstore.Log{
		ID:        aggregateID,
		Timestamp: now,
		Object:    string(schemas.BatchResultsRequest),
		Provider:  string(schemas.OpenAI),
		Model:     "gpt-4o",
		Status:    "success",
		BatchDebugParsed: &schemas.BifrostBatchDebug{
			BatchID:    batchID,
			Accounting: &schemas.BatchAccountingDebug{ModelBreakdowns: breakdowns()},
		},
	}
	echo := &logstore.Log{
		ID:        "echo-results-fetch",
		Timestamp: now.Add(time.Minute),
		Object:    string(schemas.BatchResultsRequest),
		Provider:  string(schemas.OpenAI),
		Model:     "gpt-4o",
		Status:    "success",
		BatchDebugParsed: &schemas.BifrostBatchDebug{
			BatchID:    batchID,
			Accounting: &schemas.BatchAccountingDebug{ModelBreakdowns: breakdowns(), Cost: &staleCost},
		},
	}
	require.NoError(t, store.Create(ctx, aggregate))
	require.NoError(t, store.Create(ctx, echo))

	_, err := plugin.RecalculateCosts(ctx, logstore.SearchFilters{}, 10)
	require.NoError(t, err)

	settled, err := store.FindByID(ctx, aggregateID)
	require.NoError(t, err)
	require.NotNil(t, settled.Cost, "the settlement row owns the bill")
	assertCostsEqual(t, "aggregate row cost", *settled.Cost, wantCost)

	fetched, err := store.FindByID(ctx, "echo-results-fetch")
	require.NoError(t, err)
	require.Nil(t, fetched.Cost, "an echo row must never be billed")
	require.NotNil(t, fetched.BatchDebugParsed)
	require.NotNil(t, fetched.BatchDebugParsed.Accounting)
	require.NotNil(t, fetched.BatchDebugParsed.Accounting.Cost)
	assertCostsEqual(t, "echo row displayed cost", *fetched.BatchDebugParsed.Accounting.Cost, wantCost)
	require.NotNil(t, fetched.BatchDebugParsed.Accounting.ModelBreakdowns["gpt-4o"].Cost)
}

// These tests cover calculateVideoAggregateCost and isVideoAggregateRow: a video
// settlement row (object=video_retrieve) cannot be repriced by the generic path at
// all. calculateBaseCost returns nil for video_retrieve so polling is never billed,
// and the row's dimensions — seconds, resolution, clip count — are not tokens, so
// they are nowhere in token_usage. Without the dedicated branch a reprice would wipe
// every settled video cost to nothing.

func videoSettlementRow(id string, accounting *schemas.VideoAccountingDebug, status schemas.VideoStatus) *logstore.Log {
	return &logstore.Log{
		ID:       id,
		Object:   string(schemas.VideoRetrieveRequest),
		Provider: string(schemas.OpenAI),
		Model:    "sora-2-pro",
		VideoDebugParsed: &schemas.BifrostVideoDebug{
			VideoID:    "vid_" + id,
			Status:     status,
			Accounting: accounting,
		},
	}
}

func TestIsVideoAggregateRow_OnlyTheSettlementCarriesAccounting(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	settlement := videoSettlementRow("s", &schemas.VideoAccountingDebug{
		Seconds: new(4), Size: "1792x1024", OutputCount: 1, RequestType: schemas.VideoGenerationRequest,
	}, schemas.VideoStatusCompleted)
	owned, err := jobaccounting.RepriceLog(settlement, plugin.pricingManager)
	require.NoError(t, err)
	assert.NotNil(t, owned, "the settlement row is owned by the video kind")

	// The submission row carries video_debug too, but no accounting. Object cannot
	// tell them apart either — every poll is also video_retrieve.
	submission := &logstore.Log{
		ID:               "sub",
		Object:           string(schemas.VideoGenerationRequest),
		VideoDebugParsed: &schemas.BifrostVideoDebug{VideoID: "vid_s", Status: schemas.VideoStatusQueued},
	}
	notOwned, err := jobaccounting.RepriceLog(submission, plugin.pricingManager)
	require.NoError(t, err)
	assert.Nil(t, notOwned, "the submission row carries no accounting, so no kind owns it")

	// A plain poll has no video_debug at all.
	poll, err := jobaccounting.RepriceLog(&logstore.Log{ID: "poll", Object: string(schemas.VideoRetrieveRequest)}, plugin.pricingManager)
	require.NoError(t, err)
	assert.Nil(t, poll, "a plain poll has no video_debug at all")
}

// The whole point of the dedicated branch: a banded video reprices to its band's
// rate, from dimensions that live in video_debug rather than in token_usage.
func TestCalculateVideoAggregateCost_RepricesFromCapturedDimensions(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	entry := videoSettlementRow("v1", &schemas.VideoAccountingDebug{
		Seconds:     new(4),
		Size:        "1792x1024",
		OutputCount: 1,
		RequestType: schemas.VideoGenerationRequest,
	}, schemas.VideoStatusCompleted)

	cost, videoDebugJSON, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assertCostsEqual(t, "1024p banded reprice", cost, 0.5*4)
	assert.NotEmpty(t, videoDebugJSON)

	var roundTripped schemas.BifrostVideoDebug
	require.NoError(t, sonic.UnmarshalString(videoDebugJSON, &roundTripped))
	assert.Equal(t, "1792x1024", roundTripped.Accounting.Size)
}

// Seedance settles on the task's metered tokens, so repricing must read them back
// from the accounting record rather than fall to a per-second rate it lacks.
func TestCalculateVideoAggregateCost_RepricesFromOutputTokens(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	entry := videoSettlementRow("v-seedance", &schemas.VideoAccountingDebug{
		Seconds:      new(5),
		Size:         "720p",
		OutputCount:  1,
		OutputTokens: 108900,
		RequestType:  schemas.VideoGenerationRequest,
	}, schemas.VideoStatusCompleted)
	entry.Provider = "byteplus"
	entry.Model = "dreamina-seedance-2-0-260128"

	cost, _, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assertCostsEqual(t, "per-video-token reprice", cost, 108900*0.000007)
}

// A provider that reported its own cost is right about its own bill. Without this
// a full reprice would replace an exact figure with a catalog estimate — Runware
// bills exactly, and its rows must survive a repricing pass untouched.
func TestCalculateVideoAggregateCost_KeepsProviderReportedCost(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	providerCost := 0.0432
	entry := videoSettlementRow("v2", &schemas.VideoAccountingDebug{
		Seconds:      new(4),
		Size:         "1792x1024",
		OutputCount:  1,
		RequestType:  schemas.VideoGenerationRequest,
		ProviderCost: &providerCost,
	}, schemas.VideoStatusCompleted)

	cost, _, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assertCostsEqual(t, "provider cost preserved", cost, providerCost)
	assert.NotEqual(t, 0.5*4, cost, "the catalog rate must not override the provider's own figure")
}

// A provider configured to ignore its reported cost reprices the saved video from the catalog.
func TestCalculateVideoAggregateCost_IgnoredProviderCostReprices(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	plugin.pricingManager.SetIgnoreProviderCost(schemas.OpenAI, true)
	providerCost := 0.0432
	entry := videoSettlementRow("v-ignored", &schemas.VideoAccountingDebug{
		Seconds:      new(4),
		Size:         "1792x1024",
		OutputCount:  1,
		RequestType:  schemas.VideoGenerationRequest,
		ProviderCost: &providerCost,
	}, schemas.VideoStatusCompleted)

	cost, _, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assertCostsEqual(t, "catalog rate applies", cost, 0.5*4)
}

// A failed generation settled at a real price of zero. Repricing must not turn that
// into an error and park it in the backfill for every MissingCostOnly pass to retry.
func TestCalculateVideoAggregateCost_FailedStaysZero(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	entry := videoSettlementRow("v3", &schemas.VideoAccountingDebug{
		RequestType: schemas.VideoGenerationRequest,
	}, schemas.VideoStatusFailed)

	cost, _, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assert.Zero(t, cost)
}

// Rows written before RequestType was recorded kept the creating type in Object.
// Reading it back is what keeps them repriceable at the rates they were billed with.
func TestCalculateVideoAggregateCost_LegacyRowReadsTypeFromObject(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	entry := videoSettlementRow("v4", &schemas.VideoAccountingDebug{
		Seconds:     new(4),
		Size:        "1792x1024",
		OutputCount: 1,
	}, schemas.VideoStatusCompleted)
	entry.Object = string(schemas.VideoGenerationRequest)

	cost, _, err := repriceAggregate(t, plugin, entry)
	require.NoError(t, err)
	assertCostsEqual(t, "legacy row still prices", cost, 0.5*4)
}

// TestGenericPathCannotPriceAVideoSettlement is why calculateVideoAggregateCost
// exists at all, and it holds for the row's OLD shape (object=video_generation)
// just as much as the new one — so the dedicated branch is not a workaround for
// renaming the object, it closes a gap that predates it.
//
// The aggregate row is synthesized by the settler, not logged from a provider
// response: it carries no video_generation_output, no usage, nothing. The generic
// path reconstructs a response from the row's payload and patches Seconds in from
// VideoGenerationOutputParsed — which is nil here — so it reprices to nothing and
// would wipe a settled cost on any full recalculation pass.
func TestGenericPathCannotPriceAVideoSettlement(t *testing.T) {
	plugin := newCostFidelityPlugin(t)

	for _, object := range []schemas.RequestType{schemas.VideoGenerationRequest, schemas.VideoRetrieveRequest} {
		t.Run(string(object), func(t *testing.T) {
			entry := videoSettlementRow("generic", &schemas.VideoAccountingDebug{
				Seconds:     new(4),
				Size:        "1792x1024",
				OutputCount: 1,
				RequestType: schemas.VideoGenerationRequest,
			}, schemas.VideoStatusCompleted)
			entry.Object = string(object)

			breakdown, err := plugin.calculateCostBreakdownForLog(entry)
			if err == nil && breakdown != nil {
				assert.Zero(t, breakdown.TotalCost,
					"the generic path has no dimensions to price from, so it must not invent a cost")
			}

			// The dedicated branch prices the same row correctly from video_debug.
			cost, _, err := repriceAggregate(t, plugin, entry)
			require.NoError(t, err)
			assertCostsEqual(t, "dedicated branch prices it", cost, 0.5*4)
		})
	}
}

// A failed video settled at a real, final zero. Repricing must record that as an
// answer rather than a non-result: MissingCostOnly matches "cost IS NULL OR cost
// <= 0", so a row skipped here matches again on every subsequent backfill pass and
// churns forever.
func TestFailedVideoRepricesAsSettledZeroNotSkipped(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	entry := videoSettlementRow("failed-zero", &schemas.VideoAccountingDebug{
		RequestType: schemas.VideoGenerationRequest,
	}, schemas.VideoStatusFailed)

	repriced, err := jobaccounting.RepriceLog(entry, plugin.pricingManager)
	require.NoError(t, err)
	require.NotNil(t, repriced, "the video kind owns this row and answered for it")
	assert.Zero(t, repriced.Cost)
	assert.False(t, repriced.DisplayOnly, "a failed video is settled, not display-only")

	// This is the condition persistRecalcOutcomes uses to tell a settled zero from
	// an unresolved one. Getting it wrong is invisible until the backfill never drains.
	settledZero := repriced.Cost <= 0 && !repriced.DisplayOnly
	assert.True(t, settledZero, "must persist CostUpdate{} and count as priced")
}

// TestPricingScopesForLogCarriesBilledAt guards the one pricing input a reprice
// cannot re-derive from the reconstructed response. Everything else the row was
// billed under (served tier, OCR pages, speech usage) is restored from dedicated
// columns; the billing instant has to come from the row's Timestamp the same
// way. Without it, a model on a peak/off-peak schedule resolves time-of-day
// pricing against whenever the recalculation happened to run, so the same row
// reprices to a different cost on every pass.
func TestPricingScopesForLogCarriesBilledAt(t *testing.T) {
	vk := "vk-1"
	userID := "user-1"
	ts := time.Date(2026, 8, 17, 2, 0, 0, 0, time.UTC)

	scopes := pricingScopesForLog(&logstore.Log{
		Timestamp:     ts,
		Provider:      string(schemas.DeepSeek),
		SelectedKeyID: "key-1",
		VirtualKeyID:  &vk,
		UserID:        &userID,
	})

	if !scopes.BilledAt.Equal(ts) {
		t.Fatalf("BilledAt = %v, want %v", scopes.BilledAt, ts)
	}
	if scopes.Provider != string(schemas.DeepSeek) || scopes.SelectedKeyID != "key-1" ||
		scopes.VirtualKeyID != vk || scopes.UserID != userID {
		t.Fatalf("unexpected scopes: %+v", scopes)
	}
}

func TestPricingScopesForLogNilEntry(t *testing.T) {
	if got := pricingScopesForLog(nil); !got.BilledAt.IsZero() {
		t.Fatalf("BilledAt = %v, want zero", got.BilledAt)
	}
}

// providerCostResponse mimics a provider that reports usage.cost in its own units (Cortecs credits).
func providerCostResponse() *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{
				PromptTokens:     100,
				CompletionTokens: 50,
				TotalTokens:      150,
				Cost:             &schemas.BifrostCost{TotalCost: 1067},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"},
			},
		},
	}
}

func TestAttachCostBreakdownKeepsProviderCostByDefault(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	result := providerCostResponse()
	entry := &logstore.Log{Provider: string(schemas.OpenAI), Model: "gpt-4o"}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	plugin.applyNonStreamingOutputToEntry(entry, result, false, false)
	plugin.attachCostBreakdown(ctx, entry, result)

	require.NotNil(t, entry.TokenUsageParsed.Cost)
	assert.InDelta(t, 1067, entry.TokenUsageParsed.Cost.TotalCost, 1e-12)
}

func TestAttachCostBreakdownIgnoresProviderCostWhenToggled(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	plugin.pricingManager.SetIgnoreProviderCost(schemas.OpenAI, true)
	result := providerCostResponse()
	entry := &logstore.Log{Provider: string(schemas.OpenAI), Model: "gpt-4o"}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	plugin.applyNonStreamingOutputToEntry(entry, result, false, false)
	plugin.attachCostBreakdown(ctx, entry, result)

	// gpt-4o testdata rates: input 2.5e-6/token, output 1e-5/token.
	require.NotNil(t, entry.TokenUsageParsed.Cost)
	assert.InDelta(t, 100*2.5e-6, entry.TokenUsageParsed.Cost.InputCost, 1e-12)
	assert.InDelta(t, 50*1e-5, entry.TokenUsageParsed.Cost.OutputCost, 1e-12)
	assert.InDelta(t, 100*2.5e-6+50*1e-5, entry.TokenUsageParsed.Cost.TotalCost, 1e-12)
	// The client-facing usage keeps the provider's figure.
	assert.InDelta(t, 1067, result.ChatResponse.Usage.Cost.TotalCost, 1e-12)
}

func TestCalculateCostForLogIgnoresStoredProviderCostWhenToggled(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	entry := &logstore.Log{
		ID:               "req-provider-cost",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.ChatCompletionRequest),
		Provider:         string(schemas.OpenAI),
		Model:            "gpt-4o",
		Status:           "success",
		PromptTokens:     100,
		CompletionTokens: 50,
		TotalTokens:      150,
		TokenUsageParsed: &schemas.BifrostLLMUsage{
			PromptTokens:     100,
			CompletionTokens: 50,
			TotalTokens:      150,
			Cost:             &schemas.BifrostCost{TotalCost: 1067},
		},
	}

	got, err := plugin.calculateCostForLog(entry)
	require.NoError(t, err)
	assertCostsEqual(t, "provider cost trusted by default", got, 1067)

	plugin.pricingManager.SetIgnoreProviderCost(schemas.OpenAI, true)
	got, err = plugin.calculateCostForLog(entry)
	require.NoError(t, err)
	assertCostsEqual(t, "recalc ignores provider cost", got, 100*2.5e-6+50*1e-5)
}

// A stream error with a response chunk prices BilledUsage first; the later
// attachCostBreakdown must not discard that catalog-priced breakdown.
func TestErrorBillingBreakdownSurvivesAttachWhenToggled(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	plugin.pricingManager.SetIgnoreProviderCost(schemas.OpenAI, true)
	entry := &logstore.Log{Provider: string(schemas.OpenAI), Model: "gpt-4o"}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	billed := &schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 50,
		TotalTokens:      150,
		Cost:             &schemas.BifrostCost{TotalCost: 1067},
	}
	plugin.applyErrorBillingFromBilledUsage(ctx, entry, billed, schemas.ChatCompletionStreamRequest)

	want := 100*2.5e-6 + 50*1e-5
	require.NotNil(t, entry.Cost)
	assert.InDelta(t, want, *entry.Cost, 1e-12)
	require.NotNil(t, entry.TokenUsageParsed.Cost)
	assert.InDelta(t, want, entry.TokenUsageParsed.Cost.TotalCost, 1e-12)
	assert.InDelta(t, 1067, billed.Cost.TotalCost, 1e-12, "caller's billed usage is untouched")

	// The response chunk carries no usage, so it prices to nothing.
	chunk := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionStreamRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"},
			},
		},
	}
	plugin.attachCostBreakdown(ctx, entry, chunk)

	require.NotNil(t, entry.TokenUsageParsed.Cost)
	assert.InDelta(t, want, entry.TokenUsageParsed.Cost.TotalCost, 1e-12)
}

// TestTypedPassthroughRowRepricesAsItsType pins that a passthrough row stored under its inferred type
// (object_type=responses, is_passthrough=true) reprices from its tokens exactly like a typed row of
// that type. A row still stored as passthrough has no typed shape to price from and reprices to 0,
// as it always has; typing is what makes these rows repriceable.
func TestTypedPassthroughRowRepricesAsItsType(t *testing.T) {
	plugin := newCostFidelityPlugin(t)
	usage := &schemas.BifrostLLMUsage{PromptTokens: 1200, CompletionTokens: 300, TotalTokens: 1500}
	row := func(object string, isPassthrough, stream bool) *logstore.Log {
		return &logstore.Log{
			ID:               "req-typed-passthrough",
			Timestamp:        time.Now().UTC(),
			Object:           object,
			IsPassthrough:    isPassthrough,
			Stream:           stream,
			Provider:         string(schemas.Anthropic),
			Model:            "claude-sonnet-4-20250514",
			Status:           "success",
			PromptTokens:     usage.PromptTokens,
			CompletionTokens: usage.CompletionTokens,
			TotalTokens:      usage.TotalTokens,
			TokenUsageParsed: usage.DeepCopy(),
		}
	}

	for _, tc := range []struct {
		object string
		stream bool
	}{
		{string(schemas.ResponsesRequest), false},
		{string(schemas.ResponsesStreamRequest), true},
		{string(schemas.ChatCompletionStreamRequest), true},
	} {
		t.Run(tc.object, func(t *testing.T) {
			want, err := plugin.calculateCostForLog(row(tc.object, false, tc.stream))
			require.NoError(t, err)
			require.Positive(t, want)
			got, err := plugin.calculateCostForLog(row(tc.object, true, tc.stream))
			require.NoError(t, err)
			assertCostsEqual(t, "typed passthrough row", got, want)
		})
	}

	legacy, err := plugin.calculateCostForLog(row(string(schemas.PassthroughRequest), true, false))
	require.NoError(t, err)
	assert.Zero(t, legacy, "an untyped passthrough row has nothing to reprice from")
}

// ---------------------------------------------------------------------------
// Search repricing
// ---------------------------------------------------------------------------

// newSearchRepricePlugin prices DeepSeek Search the way an operator configuring it per request
// would: a cost_per_request override on a model-less search, with the provider's own reported
// cost ignored. DeepSeek bills nothing for a search that matched nothing and reports its fee on
// the response, so ignoring that report is what makes the price come off the configured row —
// and therefore off the row's own columns on a reprice.
func newSearchRepricePlugin(t *testing.T) *LoggerPlugin {
	t.Helper()
	const searchCostPerRequest = 0.00075
	plugin := newCostFidelityPlugin(t)
	providerID := "deepseek"
	require.NoError(t, plugin.pricingManager.SetPricingOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "deepseek-search-cost",
		ScopeKind:        "provider",
		ProviderID:       &providerID,
		MatchType:        "exact",
		Pattern:          "deepseek-search",
		RequestTypes:     []schemas.RequestType{schemas.SearchRequest},
		PricingPatchJSON: `{"cost_per_request":0.00075}`,
	}}))
	plugin.pricingManager.SetIgnoreProviderCost(schemas.DeepSeek, true)
	return plugin
}

// searchResponse is the response DeepSeek returns for a Search: a result per match, and its
// reported fee on the usage when anything matched (an empty result set bills nothing).
func searchResponse(provider schemas.ModelProvider, results ...schemas.BifrostSearchResult) *schemas.BifrostResponse {
	resp := &schemas.BifrostSearchResponse{
		Results: results,
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType: schemas.SearchRequest,
			RoutingInfo: schemas.RoutingInfo{Provider: provider, Model: "deepseek-search"},
		},
	}
	if len(results) > 0 {
		resp.Usage = &schemas.BifrostLLMUsage{Cost: &schemas.BifrostCost{TotalCost: 0.00075}}
	}
	return &schemas.BifrostResponse{SearchResponse: resp}
}

// searchLogRow is a completed Search row as the logging plugin writes it: the input it captured
// and, through the output application under test, the result count cost recomputation reads.
func searchLogRow(t *testing.T, plugin *LoggerPlugin, resp *schemas.BifrostResponse, contentLoggingEnabled bool) *logstore.Log {
	t.Helper()
	entry := &logstore.Log{
		ID:        "search-row",
		Timestamp: time.Now().UTC(),
		Object:    string(schemas.SearchRequest),
		Provider:  string(schemas.DeepSeek),
		Model:     "deepseek-search",
		Status:    "success",
		ParamsParsed: toolsSearchLogParams{
			Query:          "bifrost gateway",
			IncludeContent: bifrost.Ptr(true),
		},
	}
	plugin.applyNonStreamingOutputToEntry(entry, resp, true, contentLoggingEnabled)
	require.NoError(t, entry.SerializeFields())
	return entry
}

// TestSearchRepriceMatchesLiveCost is the regression test for a Search that was billed live and
// repriced to nothing. The reprice rebuilds the response from the row, and the row keeps no
// result pages — so a rebuild with an empty result set read as "matched nothing", which pricing
// deliberately leaves free, dropping the fee the request was actually charged.
func TestSearchRepriceMatchesLiveCost(t *testing.T) {
	plugin := newSearchRepricePlugin(t)
	resp := searchResponse(schemas.DeepSeek,
		schemas.BifrostSearchResult{URL: "https://example.com/a", Title: "a", Snippet: "a"},
		schemas.BifrostSearchResult{URL: "https://example.com/b", Title: "b"},
	)

	live := liveCost(t, plugin, resp, string(schemas.DeepSeek))
	require.InDelta(t, 0.00075, live, 1e-12, "the live request is billed the configured per-request fee")

	// Read the row back the way the recalc job does: serialized, then deserialized from storage.
	stored, err := sonic.Marshal(searchLogRow(t, plugin, resp, false))
	require.NoError(t, err)
	reloaded := &logstore.Log{}
	require.NoError(t, sonic.Unmarshal(stored, &reloaded))
	require.NoError(t, reloaded.DeserializeFields())
	require.NotNil(t, reloaded.SearchResultCount, "the row must carry the result count the reprice bills from")

	repriced, err := plugin.calculateCostForLog(reloaded)
	require.NoError(t, err)
	assertCostsEqual(t, "matching Search", repriced, live)
}

// TestEmptySearchRepricesFree is the other half of the same column: a Search that matched
// nothing is a successful answer the provider does not bill, and a reprice must not turn its
// configured per-request row into a charge. The count is written as 0, which is what tells the
// reprice that this row is the no-match case rather than one whose count was never captured.
func TestEmptySearchRepricesFree(t *testing.T) {
	plugin := newSearchRepricePlugin(t)
	resp := searchResponse(schemas.DeepSeek, []schemas.BifrostSearchResult{}...)

	live := liveCost(t, plugin, resp, string(schemas.DeepSeek))
	assert.Zero(t, live, "an empty Search is not billed live")

	entry := searchLogRow(t, plugin, resp, false)
	require.NotNil(t, entry.SearchResultCount)
	require.Zero(t, *entry.SearchResultCount, "an empty result set is recorded as 0, not left NULL")

	// An empty Search, like DeepSeek's, reports no usage at all, so the generic reprice refuses
	// it with nothing to price from. Asserting that exact error keeps the test honest: a
	// regression that turned the call into a different failure, or that quietly priced the
	// per-request fee here, now fails instead of passing on the absence of an error.
	repriced, err := plugin.calculateCostForLog(entry)
	require.ErrorIs(t, err, errPricingInputsUnavailable)
	assert.Zero(t, repriced, "an empty Search must stay free on reprice, not pick up the per-request fee")
}

// TestLegacySearchRowRepricesAsBefore pins what a row written before search_result_count existed
// does. Its count is NULL, indistinguishable from the no-match case, so the reprice keeps the
// behaviour such a row had: the reconstructed response reports no results and prices as free
// rather than inventing a fee the row has no evidence for. Rows written from now on carry a count
// and reprice correctly (see TestSearchRepriceMatchesLiveCost).
func TestLegacySearchRowRepricesAsBefore(t *testing.T) {
	plugin := newSearchRepricePlugin(t)
	entry := &logstore.Log{
		ID:               "legacy-search-row",
		Timestamp:        time.Now().UTC(),
		Object:           string(schemas.SearchRequest),
		Provider:         string(schemas.DeepSeek),
		Model:            "deepseek-search",
		Status:           "success",
		TokenUsageParsed: &schemas.BifrostLLMUsage{Cost: &schemas.BifrostCost{TotalCost: 0.00075}},
	}
	require.NoError(t, entry.SerializeFields())
	require.Nil(t, entry.SearchResultCount)

	repriced, err := plugin.calculateCostForLog(entry)
	require.NoError(t, err)
	assert.Zero(t, repriced, "a row with no recorded count is not priced from a fee it cannot evidence")
}
