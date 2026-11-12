package logstore

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestSerializeFieldsDenormalizesCostBreakdown(t *testing.T) {
	log := &Log{
		TokenUsageParsed: &schemas.BifrostLLMUsage{
			PromptTokens:     1000,
			CompletionTokens: 500,
			TotalTokens:      1500,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{
				CachedReadTokens: 400,
			},
			Cost: &schemas.BifrostCost{
				InputCost:  0.0021,
				OutputCost: 0.0075,
				InputCostDetails: &schemas.InputCostDetails{
					TextCost:       0.00165,
					CachedReadCost: 0.00045,
				},
				AdditionalCost: 0.0003,
				AdditionalCostDetails: &schemas.AdditionalCostDetails{
					GuardrailCost: 0.0003,
				},
				TotalCost: 0.0099,
			},
		},
	}
	require.NoError(t, log.SerializeFields())

	// Token denorm still works.
	assert.Equal(t, 1000, log.PromptTokens)
	assert.Equal(t, 400, log.CachedReadTokens)
	// Input/output/additional cost split is denormalized for SQL aggregation.
	assert.InDelta(t, 0.0021, log.InputCost, 1e-12)
	assert.InDelta(t, 0.0075, log.OutputCost, 1e-12)
	assert.InDelta(t, 0.0003, log.AdditionalCost, 1e-12)
}

func TestSerializeFieldsLeavesCostBreakdownZeroWhenNoCost(t *testing.T) {
	log := &Log{
		TokenUsageParsed: &schemas.BifrostLLMUsage{
			PromptTokens:     10,
			CompletionTokens: 5,
			TotalTokens:      15,
		},
	}
	require.NoError(t, log.SerializeFields())
	assert.Zero(t, log.InputCost)
	assert.Zero(t, log.OutputCost)
	assert.Zero(t, log.AdditionalCost)
}

// TestSerializeFieldsAttributesOpaqueTotalToInput covers providers that report
// only a total with no per-category split (xAI usd-ticks, Runware): the
// denormalized columns must still reconcile to the cost column by attributing
// the total to the input side.
func TestSerializeFieldsAttributesOpaqueTotalToInput(t *testing.T) {
	total := 0.0042
	log := &Log{
		Cost: &total,
		TokenUsageParsed: &schemas.BifrostLLMUsage{
			PromptTokens: 100,
			// Opaque total only, no input/output/additional split.
			Cost: &schemas.BifrostCost{TotalCost: total},
		},
	}
	require.NoError(t, log.SerializeFields())
	assert.InDelta(t, total, log.InputCost, 1e-12)
	assert.Zero(t, log.OutputCost)
	assert.Zero(t, log.AdditionalCost)
	assert.InDelta(t, total, log.InputCost+log.OutputCost+log.AdditionalCost, 1e-12)
}

// TestSerializeFieldsOpaqueTotalNoUsageCarrier covers the same opaque-total
// reconciliation when there is no usage carrier at all (e.g. OCR rows before the
// plugin denormalizes): the total on the cost column still lands on input.
func TestSerializeFieldsOpaqueTotalNoUsageCarrier(t *testing.T) {
	total := 0.01
	log := &Log{Cost: &total}
	require.NoError(t, log.SerializeFields())
	assert.InDelta(t, total, log.InputCost, 1e-12)
}

func TestDeserializeFieldsReconstructsTokenUsageFromDenormalizedColumns(t *testing.T) {
	log := &Log{
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
	}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.TokenUsageParsed)
	assert.Equal(t, 10, log.TokenUsageParsed.PromptTokens)
	assert.Equal(t, 5, log.TokenUsageParsed.CompletionTokens)
	assert.Equal(t, 15, log.TokenUsageParsed.TotalTokens)
	assert.Nil(t, log.TokenUsageParsed.PromptTokensDetails)
}

func TestDeserializeFieldsPrefersSerializedTokenUsage(t *testing.T) {
	log := &Log{
		TokenUsage:       `{"prompt_tokens":99,"completion_tokens":1,"total_tokens":100}`,
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
	}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.TokenUsageParsed)
	assert.Equal(t, 99, log.TokenUsageParsed.PromptTokens)
	assert.Equal(t, 1, log.TokenUsageParsed.CompletionTokens)
	assert.Equal(t, 100, log.TokenUsageParsed.TotalTokens)
}

func TestDeserializeFieldsDoesNotReconstructTokenUsageWhenSerializedValueIsMalformed(t *testing.T) {
	log := &Log{
		TokenUsage:       `{"prompt_tokens":`,
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
	}
	require.NoError(t, log.DeserializeFields())
	assert.Nil(t, log.TokenUsageParsed)
}

func TestDeserializeFieldsSkipsTokenUsageReconstructionWhenAllZero(t *testing.T) {
	log := &Log{}
	require.NoError(t, log.DeserializeFields())
	assert.Nil(t, log.TokenUsageParsed)
}

// TestDeserializeFieldsCostBreakdownGraftsDetailFromPayload covers a normal
// hydrated row: the top-level split comes from the columns and the finer detail
// objects are grafted from token_usage.cost, which reconciles with them.
func TestDeserializeFieldsCostBreakdownGraftsDetailFromPayload(t *testing.T) {
	total := 0.0099
	log := &Log{
		Cost:           &total,
		InputCost:      0.0021,
		OutputCost:     0.0075,
		AdditionalCost: 0.0003,
		TokenUsage: `{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500,` +
			`"cost":{"input_cost":0.0021,"input_cost_details":{"cached_read_cost":0.00045},` +
			`"output_cost":0.0075,"additional_cost":0.0003,` +
			`"additional_cost_details":{"guardrail_cost":0.0003},"total_cost":0.0099}}`,
	}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.CostBreakdown)
	assert.InDelta(t, 0.0021, log.CostBreakdown.InputCost, 1e-12)
	assert.InDelta(t, 0.0075, log.CostBreakdown.OutputCost, 1e-12)
	assert.InDelta(t, 0.0003, log.CostBreakdown.AdditionalCost, 1e-12)
	assert.InDelta(t, 0.0099, log.CostBreakdown.TotalCost, 1e-12)
	require.NotNil(t, log.CostBreakdown.InputCostDetails)
	assert.InDelta(t, 0.00045, log.CostBreakdown.InputCostDetails.CachedReadCost, 1e-12)
	require.NotNil(t, log.CostBreakdown.AdditionalCostDetails)
	assert.InDelta(t, 0.0003, log.CostBreakdown.AdditionalCostDetails.GuardrailCost, 1e-12)
}

// TestDeserializeFieldsCostBreakdownPrefersColumnsOnReprice covers a repriced row:
// BulkUpdateCost refreshes the columns and the cost column but leaves the
// token_usage blob stale. The top-level split must track the fresh columns, and
// stale detail must NOT be grafted since it no longer reconciles.
func TestDeserializeFieldsCostBreakdownPrefersColumnsOnReprice(t *testing.T) {
	total := 0.02 // repriced upward
	log := &Log{
		Cost:           &total,
		InputCost:      0.005,
		OutputCost:     0.015,
		AdditionalCost: 0,
		// Stale payload from before the reprice.
		TokenUsage: `{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500,` +
			`"cost":{"input_cost":0.0021,"input_cost_details":{"cached_read_cost":0.00045},` +
			`"output_cost":0.0075,"total_cost":0.0099}}`,
	}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.CostBreakdown)
	assert.InDelta(t, 0.005, log.CostBreakdown.InputCost, 1e-12)
	assert.InDelta(t, 0.015, log.CostBreakdown.OutputCost, 1e-12)
	assert.InDelta(t, total, log.CostBreakdown.TotalCost, 1e-12)
	// Stale detail is dropped because it no longer matches the column split.
	assert.Nil(t, log.CostBreakdown.InputCostDetails)
	assert.Nil(t, log.CostBreakdown.OutputCostDetails)
}

// TestDeserializeFieldsCostBreakdownOpaqueTotal covers opaque-total providers
// (xAI, Runware): the whole total is attributed to input in the columns, and no
// detail is grafted since the payload's zero input does not reconcile.
func TestDeserializeFieldsCostBreakdownOpaqueTotal(t *testing.T) {
	total := 0.0042
	log := &Log{
		Cost:      &total,
		InputCost: 0.0042, // SerializeFields attributes the opaque total to input
	}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.CostBreakdown)
	assert.InDelta(t, total, log.CostBreakdown.InputCost, 1e-12)
	assert.Zero(t, log.CostBreakdown.OutputCost)
	assert.InDelta(t, total, log.CostBreakdown.TotalCost, 1e-12)
	assert.Nil(t, log.CostBreakdown.InputCostDetails)
}

// TestDeserializeFieldsCostBreakdownOpaqueProviderPayload covers a provider that
// reported only a total in token_usage.cost: the columns still attribute it to
// input, but cost_breakdown leaves the split empty so the UI shows only the total.
func TestDeserializeFieldsCostBreakdownOpaqueProviderPayload(t *testing.T) {
	total := 1067.0
	log := &Log{
		Cost:       &total,
		InputCost:  total,
		TokenUsage: `{"prompt_tokens":2000,"completion_tokens":400,"total_tokens":2400,"cost":{"total_cost":1067}}`,
	}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.CostBreakdown)
	assert.Zero(t, log.CostBreakdown.InputCost)
	assert.Zero(t, log.CostBreakdown.OutputCost)
	assert.InDelta(t, total, log.CostBreakdown.TotalCost, 1e-12)
	assert.InDelta(t, total, log.InputCost, 1e-12, "column keeps reconciling for SQL aggregates")
}

// TestDeserializeFieldsCostBreakdownStaleOpaquePayloadAfterReprice covers a row
// repriced to an input-only cost while token_usage still holds the old opaque
// provider total: the totals no longer reconcile, so input is shown.
func TestDeserializeFieldsCostBreakdownStaleOpaquePayloadAfterReprice(t *testing.T) {
	total := 0.002
	log := &Log{
		Cost:       &total,
		InputCost:  total,
		TokenUsage: `{"prompt_tokens":2000,"total_tokens":2000,"cost":{"total_cost":1067}}`,
	}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.CostBreakdown)
	assert.InDelta(t, total, log.CostBreakdown.InputCost, 1e-12)
}

// TestDeserializeFieldsCostBreakdownLegacyTotalOnly covers rows written before the
// split columns existed: only the cost column is set, so the total is attributed
// to input and the breakdown still reconciles.
func TestDeserializeFieldsCostBreakdownLegacyTotalOnly(t *testing.T) {
	total := 0.0123
	log := &Log{Cost: &total}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.CostBreakdown)
	assert.InDelta(t, total, log.CostBreakdown.InputCost, 1e-12)
	assert.Zero(t, log.CostBreakdown.OutputCost)
	assert.Zero(t, log.CostBreakdown.AdditionalCost)
	assert.InDelta(t, total, log.CostBreakdown.TotalCost, 1e-12)
}

// TestDeserializeFieldsCostBreakdownFromColumns covers rows where token_usage.cost
// is gone (OCR, offloaded, content-hidden, rebuilt-stub, list rows): cost_breakdown
// is derived from the denormalized columns, carrying the top-level split but no
// per-category detail.
func TestDeserializeFieldsCostBreakdownFromColumns(t *testing.T) {
	total := 0.0099
	log := &Log{
		Cost:           &total,
		InputCost:      0.0021,
		OutputCost:     0.0075,
		AdditionalCost: 0.0003,
	}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.CostBreakdown)
	assert.InDelta(t, 0.0021, log.CostBreakdown.InputCost, 1e-12)
	assert.InDelta(t, 0.0075, log.CostBreakdown.OutputCost, 1e-12)
	assert.InDelta(t, 0.0003, log.CostBreakdown.AdditionalCost, 1e-12)
	assert.InDelta(t, total, log.CostBreakdown.TotalCost, 1e-12)
	assert.Nil(t, log.CostBreakdown.InputCostDetails)
}

// TestDeserializeFieldsCostBreakdownNilWhenNoCost: a row with no cost gets no
// cost_breakdown, so the field tracks the scalar cost field.
func TestDeserializeFieldsCostBreakdownNilWhenNoCost(t *testing.T) {
	log := &Log{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
	require.NoError(t, log.DeserializeFields())
	assert.Nil(t, log.CostBreakdown)
}

// TestMCPToolLogGovernanceSetsRoundTrip covers the multi-valued attribution
// surviving storage. The ids and names are written as separate JSON columns but
// read back index-aligned, which is what lets DAC filter the two together.
func TestMCPToolLogGovernanceSetsRoundTrip(t *testing.T) {
	entry := &MCPToolLog{
		TeamIDsParsed: []string{"team1", "team2"}, TeamNamesParsed: []string{"Team One", "Team Two"},
		CustomerIDsParsed: []string{"cust1"}, CustomerNamesParsed: []string{"Customer One"},
		BusinessUnitIDsParsed: []string{"bu1"}, BusinessUnitNamesParsed: []string{"BU One"},
		BudgetIDsParsed: []string{"budget1"}, RateLimitIDsParsed: []string{"rl1"},
	}
	if err := entry.SerializeFields(); err != nil {
		t.Fatalf("serialize: %v", err)
	}
	if entry.TeamIDs == nil || entry.TeamNames == nil || entry.BudgetIDs == nil {
		t.Fatalf("sets not written to their columns: %+v", entry)
	}

	stored := &MCPToolLog{
		TeamIDs: entry.TeamIDs, TeamNames: entry.TeamNames,
		CustomerIDs: entry.CustomerIDs, CustomerNames: entry.CustomerNames,
		BusinessUnitIDs: entry.BusinessUnitIDs, BusinessUnitNames: entry.BusinessUnitNames,
		BudgetIDs: entry.BudgetIDs, RateLimitIDs: entry.RateLimitIDs,
	}
	if err := stored.DeserializeFields(); err != nil {
		t.Fatalf("deserialize: %v", err)
	}
	for _, field := range []struct {
		name      string
		got, want []string
	}{
		{"team_ids", stored.TeamIDsParsed, entry.TeamIDsParsed},
		{"team_names", stored.TeamNamesParsed, entry.TeamNamesParsed},
		{"customer_ids", stored.CustomerIDsParsed, entry.CustomerIDsParsed},
		{"customer_names", stored.CustomerNamesParsed, entry.CustomerNamesParsed},
		{"business_unit_ids", stored.BusinessUnitIDsParsed, entry.BusinessUnitIDsParsed},
		{"business_unit_names", stored.BusinessUnitNamesParsed, entry.BusinessUnitNamesParsed},
		{"budget_ids", stored.BudgetIDsParsed, entry.BudgetIDsParsed},
		{"rate_limit_ids", stored.RateLimitIDsParsed, entry.RateLimitIDsParsed},
	} {
		if len(field.got) != len(field.want) {
			t.Fatalf("%s = %v, want %v", field.name, field.got, field.want)
		}
		for i := range field.want {
			if field.got[i] != field.want[i] {
				t.Fatalf("%s = %v, want %v", field.name, field.got, field.want)
			}
		}
	}
}

func TestAgentLogGovernanceSetsRoundTrip(t *testing.T) {
	entry := &AgentLog{
		TeamIDsParsed: []string{"team1", "team2"}, TeamNamesParsed: []string{"Team One", "Team Two"},
		CustomerIDsParsed: []string{"cust1"}, CustomerNamesParsed: []string{"Customer One"},
		BusinessUnitIDsParsed: []string{"bu1"}, BusinessUnitNamesParsed: []string{"BU One"},
		BudgetIDsParsed: []string{"budget1"}, RateLimitIDsParsed: []string{"rl1"},
	}
	require.NoError(t, entry.SerializeFields())
	stored := &AgentLog{
		TeamIDs: entry.TeamIDs, TeamNames: entry.TeamNames,
		CustomerIDs: entry.CustomerIDs, CustomerNames: entry.CustomerNames,
		BusinessUnitIDs: entry.BusinessUnitIDs, BusinessUnitNames: entry.BusinessUnitNames,
		BudgetIDs: entry.BudgetIDs, RateLimitIDs: entry.RateLimitIDs,
	}
	require.NoError(t, stored.DeserializeFields())
	assert.Equal(t, entry.TeamIDsParsed, stored.TeamIDsParsed)
	assert.Equal(t, entry.TeamNamesParsed, stored.TeamNamesParsed)
	assert.Equal(t, entry.CustomerIDsParsed, stored.CustomerIDsParsed)
	assert.Equal(t, entry.CustomerNamesParsed, stored.CustomerNamesParsed)
	assert.Equal(t, entry.BusinessUnitIDsParsed, stored.BusinessUnitIDsParsed)
	assert.Equal(t, entry.BusinessUnitNamesParsed, stored.BusinessUnitNamesParsed)
	assert.Equal(t, entry.BudgetIDsParsed, stored.BudgetIDsParsed)
	assert.Equal(t, entry.RateLimitIDsParsed, stored.RateLimitIDsParsed)
}

// TestAgentLogOverheadBreakdownUsesCurrentShape verifies A2A rows use the compact LLM storage shape.
func TestAgentLogOverheadBreakdownUsesCurrentShape(t *testing.T) {
	buckets := []OverheadBucket{
		{Name: "a2a.transport", Kind: "internal", DurationUs: 12.5},
		{Name: "plugin.logging", Kind: "plugin", DurationUs: 3.75},
	}
	entry := &AgentLog{OverheadBreakdownParsed: buckets}
	require.NoError(t, entry.SerializeFields())
	assert.Equal(t, `{"a2a.transport":12.5,"plugin.logging":3.75}`, entry.OverheadBreakdown)

	stored := &AgentLog{OverheadBreakdown: entry.OverheadBreakdown}
	require.NoError(t, stored.DeserializeFields())
	require.Len(t, stored.OverheadBreakdownParsed, 2)
	assert.Equal(t, "a2a.transport", stored.OverheadBreakdownParsed[0].Name)
	assert.Equal(t, 12.5, stored.OverheadBreakdownParsed[0].DurationUs)
	assert.Equal(t, "plugin.logging", stored.OverheadBreakdownParsed[1].Name)
	assert.Equal(t, 3.75, stored.OverheadBreakdownParsed[1].DurationUs)
}

// TestAgentLogOverheadBreakdownDoesNotReadUnshippedLegacyShape avoids compatibility for unreleased A2A rows.
func TestAgentLogOverheadBreakdownDoesNotReadUnshippedLegacyShape(t *testing.T) {
	entry := &AgentLog{OverheadBreakdown: `[{"name":"a2a.transport","duration_us":12.5}]`}
	require.NoError(t, entry.DeserializeFields())
	assert.Nil(t, entry.OverheadBreakdownParsed)
}

// TestMCPToolLogGovernanceSetsTolerateCorruptJSON keeps one unreadable column
// from failing the whole read: the row is still worth serving without it.
func TestMCPToolLogGovernanceSetsTolerateCorruptJSON(t *testing.T) {
	corrupt := "{not json"
	entry := &MCPToolLog{TeamIDs: &corrupt}
	if err := entry.DeserializeFields(); err != nil {
		t.Fatalf("deserialize must not fail on a corrupt column: %v", err)
	}
	if entry.TeamIDsParsed != nil {
		t.Fatalf("team_ids = %v, want nil", entry.TeamIDsParsed)
	}
}

func TestSerializeFieldsStoresWebSearchAsNumSearchQueries(t *testing.T) {
	stale := 1
	usage := &schemas.BifrostLLMUsage{
		TotalTokens:             15,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{ReasoningTokens: 4, NumSearchQueries: &stale},
		ToolUsage:               &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: 3}},
	}
	log := &Log{TokenUsageParsed: usage}
	require.NoError(t, log.SerializeFields())

	assert.NotContains(t, log.TokenUsage, "tool_usage")
	assert.JSONEq(t, `{"total_tokens":15,"completion_tokens_details":{"reasoning_tokens":4,"num_search_queries":3}}`, log.TokenUsage)
	// The caller's usage keeps its own shape.
	require.NotNil(t, usage.ToolUsage)
	assert.Equal(t, 1, *usage.CompletionTokensDetails.NumSearchQueries)

	onlyTool := &Log{TokenUsageParsed: &schemas.BifrostLLMUsage{TotalTokens: 1, ToolUsage: &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: 2}}}}
	require.NoError(t, onlyTool.SerializeFields())
	assert.JSONEq(t, `{"total_tokens":1,"completion_tokens_details":{"num_search_queries":2}}`, onlyTool.TokenUsage)
}

func TestDeserializeFieldsRebuildsToolUsageFromNumSearchQueries(t *testing.T) {
	log := &Log{TokenUsage: `{"total_tokens":15,"completion_tokens_details":{"num_search_queries":3}}`}
	require.NoError(t, log.DeserializeFields())
	require.NotNil(t, log.TokenUsageParsed.ToolUsage)
	assert.Equal(t, 3, log.TokenUsageParsed.ToolUsage.WebSearch.NumRequests)

	null := &Log{TokenUsage: `null`}
	require.NoError(t, null.DeserializeFields())
	assert.Nil(t, null.TokenUsageParsed)

	none := &Log{TokenUsage: `{"total_tokens":15}`}
	require.NoError(t, none.DeserializeFields())
	assert.Nil(t, none.TokenUsageParsed.ToolUsage)

	// Round trip: what the gateway writes, a later read prices.
	written := &Log{TokenUsageParsed: &schemas.BifrostLLMUsage{TotalTokens: 1, ToolUsage: &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: 5}}}}
	require.NoError(t, written.SerializeFields())
	read := &Log{TokenUsage: written.TokenUsage}
	require.NoError(t, read.DeserializeFields())
	assert.Equal(t, 5, read.TokenUsageParsed.ToolUsage.WebSearch.NumRequests)
	assert.Equal(t, 5, *read.TokenUsageParsed.CompletionTokensDetails.NumSearchQueries)
}

func TestOverheadBreakdownRoundTripsNameKeyedObject(t *testing.T) {
	buckets := []OverheadBucket{
		{Name: "transport-context", Kind: "internal", DurationUs: 25.937},
		{Name: "plugin.logging", Kind: "plugin", DurationUs: 405.708},
		{Name: "middleware.auth", Kind: "internal", DurationUs: 12},
		{Name: "scheduling", Kind: "scheduling", DurationUs: 641.4669999999996},
	}
	log := &Log{OverheadBreakdownParsed: buckets}
	require.NoError(t, log.SerializeFields())

	// Names as keys, microseconds as values, in arrival order (not map-sorted).
	assert.Equal(t,
		`{"transport-context":25.937,"plugin.logging":405.708,"middleware.auth":12,"scheduling":641.4669999999996}`,
		log.OverheadBreakdown)

	out := &Log{OverheadBreakdown: log.OverheadBreakdown}
	out.DeserializeFields()
	require.Len(t, out.OverheadBreakdownParsed, len(buckets))
	for i, want := range buckets {
		assert.Equal(t, want.Name, out.OverheadBreakdownParsed[i].Name, "bucket %d", i)
		assert.Equal(t, want.DurationUs, out.OverheadBreakdownParsed[i].DurationUs, "bucket %d", i)
	}
}

func TestOverheadBreakdownPreservesChronologicalOrder(t *testing.T) {
	// framework/warp truncates by position, so map-order decoding would pick at random.
	names := []string{"transport-context", "middleware.auth", "request-unmarshal", "convertor",
		"handle-setup", "plugin.logging", "key.selection", "queue-wait", "response-parse", "scheduling"}
	in := make([]OverheadBucket, 0, len(names))
	for i, n := range names {
		in = append(in, OverheadBucket{Name: n, DurationUs: float64(i + 1)})
	}
	log := &Log{OverheadBreakdownParsed: in}
	require.NoError(t, log.SerializeFields())

	for attempt := 0; attempt < 20; attempt++ {
		out := &Log{OverheadBreakdown: log.OverheadBreakdown}
		out.DeserializeFields()
		require.Len(t, out.OverheadBreakdownParsed, len(names))
		got := make([]string, 0, len(names))
		for _, b := range out.OverheadBreakdownParsed {
			got = append(got, b.Name)
		}
		assert.Equal(t, names, got, "order must be stable across reads (attempt %d)", attempt)
	}
}

func TestOverheadBreakdownEscapesUnusualNames(t *testing.T) {
	// An out-of-tree plugin name needing escapes must not reach the fast append path.
	odd := "plugin.od\"d\\name\twith\ncontrols"
	log := &Log{OverheadBreakdownParsed: []OverheadBucket{
		{Name: odd, DurationUs: 3.5},
		{Name: "key.selection", DurationUs: 1.75},
	}}
	require.NoError(t, log.SerializeFields())

	// Parsed rather than compared to a hand-escaped literal.
	var probe map[string]float64
	require.NoError(t, json.Unmarshal([]byte(log.OverheadBreakdown), &probe),
		"stored value must be valid JSON: %s", log.OverheadBreakdown)
	assert.Equal(t, 3.5, probe[odd])
	assert.Equal(t, 1.75, probe["key.selection"])

	out := &Log{OverheadBreakdown: log.OverheadBreakdown}
	out.DeserializeFields()
	require.Len(t, out.OverheadBreakdownParsed, 2)
	assert.Equal(t, odd, out.OverheadBreakdownParsed[0].Name)
	assert.Equal(t, "key.selection", out.OverheadBreakdownParsed[1].Name)
}

func TestOverheadBreakdownReadsLegacyArrayForm(t *testing.T) {
	// Rows from before the switch, with and without the kind field that used to be there.
	for _, raw := range []string{
		`[{"name":"key.selection","kind":"internal","duration_us":1.8},{"name":"plugin.otel","kind":"plugin","duration_us":2.7}]`,
		`[{"name":"key.selection","duration_us":1.8},{"name":"plugin.otel","duration_us":2.7}]`,
	} {
		log := &Log{OverheadBreakdown: raw}
		log.DeserializeFields()
		require.Len(t, log.OverheadBreakdownParsed, 2, raw)
		assert.Equal(t, "key.selection", log.OverheadBreakdownParsed[0].Name)
		assert.Equal(t, 1.8, log.OverheadBreakdownParsed[0].DurationUs)
		assert.Equal(t, "plugin.otel", log.OverheadBreakdownParsed[1].Name)
	}
}

func TestOverheadBreakdownToleratesMalformedInput(t *testing.T) {
	cases := map[string]int{
		"":                                 0,
		"not json":                         0,
		"{}":                               0,
		"[]":                               0,
		`{"key.selection":}`:               0, // truncated value
		`{"key.selection":"nope"}`:         0, // non-numeric duration
		`{"key.selection":1.5,"x":"nope"}`: 1, // keeps what it can
		// An unreleased tuple encoding briefly existed on a branch. Deliberately not
		// decoded: nothing shipped it, so no row in the wild carries it.
		`[[4,25.937]]`:  0,
		`[2,[4,25937]]`: 0,
	}
	for raw, want := range cases {
		log := &Log{OverheadBreakdown: raw}
		log.DeserializeFields()
		assert.Len(t, log.OverheadBreakdownParsed, want, "raw=%q", raw)
	}
}

func TestOverheadBreakdownDropsNonFiniteDurations(t *testing.T) {
	// A bare NaN/±Inf is invalid JSON and would cost every bucket on the row.
	cases := []struct {
		label string
		in    []OverheadBucket
		want  string
	}{
		{"NaN first", []OverheadBucket{
			{Name: "scheduling", DurationUs: math.NaN()},
			{Name: "key.selection", DurationUs: 1.75},
		}, `{"key.selection":1.75}`},
		{"NaN last", []OverheadBucket{
			{Name: "key.selection", DurationUs: 1.75},
			{Name: "scheduling", DurationUs: math.NaN()},
		}, `{"key.selection":1.75}`},
		{"Inf in the middle", []OverheadBucket{
			{Name: "key.selection", DurationUs: 1.75},
			{Name: "scheduling", DurationUs: math.Inf(1)},
			{Name: "queue-wait", DurationUs: 2.5},
		}, `{"key.selection":1.75,"queue-wait":2.5}`},
		{"all non-finite", []OverheadBucket{
			{Name: "scheduling", DurationUs: math.Inf(-1)},
		}, ""},
	}
	for _, c := range cases {
		log := &Log{OverheadBreakdownParsed: c.in}
		require.NoError(t, log.SerializeFields(), c.label)
		assert.Equal(t, c.want, log.OverheadBreakdown, c.label)
		if c.want != "" {
			assert.True(t, json.Valid([]byte(log.OverheadBreakdown)), "%s: must stay valid JSON", c.label)
		}
	}
}

// TestPGSafeText pins that pgSafeText removes the bytes Postgres TEXT rejects
// (NUL, invalid UTF-8) and leaves everything else byte-for-byte.
func TestPGSafeText(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"clean_ascii", "hello", "hello"},
		{"clean_multibyte", "café ☕ 日本", "café ☕ 日本"},
		{"empty", "", ""},
		{"raw_nul", "a\x00b\x00", "ab"},
		{"invalid_byte", "a\xffb", "a\uFFFDb"},
		{"truncated_rune", "caf\xc3", "caf\uFFFD"},
		{"nul_and_invalid", "\x00\xfe", "\uFFFD"},
		{"nul_only_stays_non_empty", "\x00\x00", "\uFFFD"},
		{"literal_escape_text_untouched", `\u0000`, `\u0000`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, pgSafeText(c.in))
		})
	}
}

// TestPGSafeText_CleanInputDoesNotAllocate pins the common-case cost: a clean
// string is returned as-is.
func TestPGSafeText_CleanInputDoesNotAllocate(t *testing.T) {
	s := strings.Repeat(`{"role":"user","content":"héllo"}`, 1000)
	allocs := testing.AllocsPerRun(100, func() { _ = pgSafeText(s) })
	assert.Zero(t, allocs)
}

// TestSanitizeJSONForJSONB pins the escape-aware JSON sanitizer: \u0000 and
// unpaired surrogates are removed or replaced, valid pairs and escaped
// backslashes are kept, and the output always casts to jsonb.
func TestSanitizeJSONForJSONB(t *testing.T) {
	bs := `\`
	cases := []struct{ name, in, want string }{
		{"no_escapes", `{"a":"b"}`, `{"a":"b"}`},
		{"nul_escape_dropped", `{"a":"x` + bs + `u0000y"}`, `{"a":"xy"}`},
		{"escaped_backslash_then_u0000_kept", `{"a":"` + bs + bs + `u0000"}`, `{"a":"` + bs + bs + `u0000"}`},
		{"escaped_backslash_then_real_nul", `{"a":"` + bs + bs + bs + `u0000"}`, `{"a":"` + bs + bs + `"}`},
		{"lone_high_surrogate", `["` + bs + `ud800"]`, `["` + bs + `ufffd"]`},
		{"lone_low_surrogate", `["` + bs + `uDC00x"]`, `["` + bs + `ufffdx"]`},
		{"high_then_non_low", `["` + bs + `ud800` + bs + `u0041"]`, `["` + bs + `ufffd` + bs + `u0041"]`},
		{"valid_pair_kept", `["` + bs + `ud83d` + bs + `ude00"]`, `["` + bs + `ud83d` + bs + `ude00"]`},
		{"other_escapes_kept", `["` + bs + `n` + bs + `"` + bs + `u00e9"]`, `["` + bs + `n` + bs + `"` + bs + `u00e9"]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, sanitizeJSONForJSONB(c.in))
		})
	}
}

// BenchmarkPGTextSafetyRow measures the Postgres text-safety callback on one
// already-serialized logs row with clean content, the common case: a small row
// and a row carrying a 1 MiB input history.
func BenchmarkPGTextSafetyRow(b *testing.B) {
	sch, err := schema.Parse(&Log{}, &sync.Map{}, schema.NamingStrategy{})
	require.NoError(b, err)
	stmt := &gorm.Statement{Context: context.Background(), Schema: sch}
	fields := pgTextFields(sch)
	small := `[{"role":"user","content":"What is the capital of France?"}]`
	large := `[{"role":"user","content":"` + strings.Repeat("héllo wörld ", 1<<20/13) + `"}]`
	for _, c := range []struct {
		name    string
		history string
	}{{"small", small}, {"1MiB", large}} {
		b.Run(c.name, func(b *testing.B) {
			team := `["team-1"]`
			row := &Log{ID: "id", Provider: "openai", Model: "gpt-4o", Status: "success", Object: "chat.completion",
				InputHistory: c.history, OutputMessage: `{"role":"assistant","content":"Paris"}`, TeamIDs: &team,
				TokenUsage: `{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}`}
			rv := reflect.ValueOf(row).Elem()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				pgSanitizeRows(stmt, fields, rv)
			}
		})
	}
}

func TestLogPassthroughObjectType(t *testing.T) {
	require.Equal(t, "chat_completion", (&Log{Object: "chat_completion"}).PassthroughObjectType())
	require.Equal(t, "passthrough", (&Log{Object: "chat_completion", IsPassthrough: true}).PassthroughObjectType())
	require.Equal(t, "passthrough_stream", (&Log{Object: "chat_completion_stream", IsPassthrough: true, Stream: true}).PassthroughObjectType())
	require.Equal(t, "passthrough", (&Log{Object: "passthrough", IsPassthrough: true}).PassthroughObjectType())
}

// TestSearchFiltersDecodesScalarMetadataFilter pins that metadata_filters still decodes in the
// one-value-per-key form written before several values per key existed: a queued cost-recalc job
// or an older API client sends {"env":"prod"}, which must read as one accepted value.
func TestSearchFiltersDecodesScalarMetadataFilter(t *testing.T) {
	var f SearchFilters
	require.NoError(t, json.Unmarshal([]byte(`{"metadata_filters":{"env":"prod","region":["us","eu"],"empty":""}}`), &f))
	require.Equal(t, map[string][]string{"env": {"prod"}, "region": {"us", "eu"}}, map[string][]string(f.MetadataFilters))

	var bad SearchFilters
	require.Error(t, json.Unmarshal([]byte(`{"metadata_filters":{"env":7}}`), &bad))
}

// Container sessions have no legacy column, so repricing a stored log relies on them surviving the round trip.
func TestContainerSessionsSurviveLogRoundTrip(t *testing.T) {
	log := &Log{TokenUsageParsed: &schemas.BifrostLLMUsage{
		TotalTokens:             1,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{},
		ToolUsage: &schemas.ToolUsage{
			WebSearch:         &schemas.WebSearchToolUsage{NumRequests: 2},
			ContainerSessions: map[string]int{"4g": 1},
		},
	}}
	require.NoError(t, log.SerializeFields())
	assert.Contains(t, log.TokenUsage, `"container_sessions":{"4g":1}`)

	read := &Log{TokenUsage: log.TokenUsage}
	require.NoError(t, read.DeserializeFields())
	require.NotNil(t, read.TokenUsageParsed.ToolUsage)
	assert.Equal(t, map[string]int{"4g": 1}, read.TokenUsageParsed.ToolUsage.ContainerSessions)
	assert.Equal(t, 2, read.TokenUsageParsed.ToolUsage.WebSearch.NumRequests)
}

func TestImageGenToolUsageLogRoundTrip(t *testing.T) {
	log := &Log{TokenUsageParsed: &schemas.BifrostLLMUsage{TotalTokens: 1, ToolUsage: &schemas.ToolUsage{
		ImageGenModel: "gpt-image-1-mini",
		ImageGen:      &schemas.ImageGenToolUsage{OutputTokens: 5000, TotalTokens: 5000},
	}}}
	require.NoError(t, log.SerializeFields())
	read := &Log{TokenUsage: log.TokenUsage}
	require.NoError(t, read.DeserializeFields())
	require.NotNil(t, read.TokenUsageParsed.ToolUsage)
	assert.Equal(t, 5000, read.TokenUsageParsed.ToolUsage.ImageGen.OutputTokens)
	assert.Equal(t, "gpt-image-1-mini", read.TokenUsageParsed.ToolUsage.ImageGenModel)

	// OpenAI sends this zero block on every response; storing it would only grow the row.
	zero := &Log{TokenUsageParsed: &schemas.BifrostLLMUsage{TotalTokens: 1, ToolUsage: &schemas.ToolUsage{ImageGen: &schemas.ImageGenToolUsage{}}}}
	require.NoError(t, zero.SerializeFields())
	assert.NotContains(t, zero.TokenUsage, "tool_usage")
}

// The input fingerprint is a matching key for the trace linker: a log row served through the API
// never carries it, so a reader cannot test guesses against a hash of a prompt that was not logged.
func TestLogJSONOmitsTheInputFingerprint(t *testing.T) {
	fingerprint := "abc123"
	traceID := "t1"
	data, err := json.Marshal(&Log{ID: "l1", InputFingerprint: &fingerprint, TraceID: &traceID})
	require.NoError(t, err)
	assert.NotContains(t, string(data), "input_fingerprint")
	assert.Contains(t, string(data), `"trace_id":"t1"`)
}
