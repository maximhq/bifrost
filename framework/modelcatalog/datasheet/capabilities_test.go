package datasheet

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// TestIsEmptyModelCapabilities distinguishes empty containers from explicit scalar overrides.
func TestIsEmptyModelCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name  string
		data  string
		empty bool
	}{
		{"zero value", `{}`, true},
		{"null parameters", `{"model_parameters":null}`, true},
		{"declared empty parameters", `{"model_parameters":[]}`, false},
		{"empty containers", `{"supported_endpoints":[],"server_tools":{},"reasoning_budget":{}}`, true},
		{"empty nested elements", `{"model_parameters":[{},null,{"id":""}]}`, true},
		{"explicit false", `{"supports_function_calling":false}`, false},
		{"explicit zero", `{"min_output_tokens":0}`, false},
		{"explicit empty string", `{"synthetic_structured_output_tool_prefix":""}`, false},
		{"map entry", `{"unsupported_fields":{"temperature":false}}`, false},
		{"endpoint", `{"supported_endpoints":["/v1/responses"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var caps schemas.ModelCapabilities
			if err := json.Unmarshal([]byte(tc.data), &caps); err != nil {
				t.Fatal(err)
			}
			if got := IsEmptyModelCapabilities(&caps); got != tc.empty {
				t.Fatalf("IsEmptyModelCapabilities(%s) = %t, want %t", tc.data, got, tc.empty)
			}
		})
	}
}

// BenchmarkIsEmptyModelCapabilities measures the shared check used during sync
// and capability cache misses, without database or JSON decoding costs.
func BenchmarkIsEmptyModelCapabilities(b *testing.B) {
	for name, caps := range map[string]*schemas.ModelCapabilities{
		"empty":       {},
		"token_limit": {MaxOutputTokens: capabilityIntPtr(32000)},
		"endpoints":   {SupportedEndpoints: []string{"/v1/chat/completions"}},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				IsEmptyModelCapabilities(caps)
			}
		})
	}
}

func TestGetCapabilityEntry_PrefersChatThenResponsesThenCompletion(t *testing.T) {
	contextLengthChat := 128000
	maxInputTokensChat := 64000
	maxOutputTokensChat := 16000
	modality := "text"

	s := testStore(t, nil)
	fillTable(s.pricingData, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "responses"): {
			Model:           "gpt-4o",
			Provider:        "openai",
			Mode:            "responses",
			ContextLength:   capabilityIntPtr(200000),
			MaxInputTokens:  capabilityIntPtr(100000),
			MaxOutputTokens: capabilityIntPtr(32000),
		},
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model:           "gpt-4o",
			Provider:        "openai",
			Mode:            "chat",
			ContextLength:   &contextLengthChat,
			MaxInputTokens:  &maxInputTokensChat,
			MaxOutputTokens: &maxOutputTokensChat,
			Architecture: &schemas.Architecture{
				Modality: &modality,
			},
		},
	})

	entry := s.GetCapabilityEntry("gpt-4o", schemas.OpenAI)
	if entry == nil {
		t.Fatal("expected capability entry")
	}
	if entry.Mode != "chat" {
		t.Fatalf("expected chat mode to win, got %q", entry.Mode)
	}
	if entry.ContextLength == nil || *entry.ContextLength != contextLengthChat {
		t.Fatalf("expected context_length=%d, got %#v", contextLengthChat, entry.ContextLength)
	}
	if entry.MaxInputTokens == nil || *entry.MaxInputTokens != maxInputTokensChat {
		t.Fatalf("expected max_input_tokens=%d, got %#v", maxInputTokensChat, entry.MaxInputTokens)
	}
	if entry.MaxOutputTokens == nil || *entry.MaxOutputTokens != maxOutputTokensChat {
		t.Fatalf("expected max_output_tokens=%d, got %#v", maxOutputTokensChat, entry.MaxOutputTokens)
	}
	if entry.Architecture == nil || entry.Architecture.Modality == nil || *entry.Architecture.Modality != modality {
		t.Fatalf("expected architecture modality=%q, got %#v", modality, entry.Architecture)
	}
}

func TestGetCapabilityEntry_FallsBackToAnyModeDeterministically(t *testing.T) {
	s := testStore(t, nil)
	s.SetPricingRowsForTest([]configstoreTables.TableModelPricing{{
		Model:           "imagen",
		Provider:        "vertex",
		Mode:            "image_generation",
		ContextLength:   capabilityIntPtr(4096),
		MaxOutputTokens: capabilityIntPtr(1),
	}})

	entry := s.GetCapabilityEntry("imagen", schemas.Vertex)
	if entry == nil {
		t.Fatal("expected capability entry")
	}
	if entry.Mode != "image_generation" {
		t.Fatalf("expected image_generation fallback, got %q", entry.Mode)
	}
}

// Rows that differ only by casing collapse to the lowercase one, and the any-mode
// scan returns that same row whatever casing the request uses.
func TestGetCapabilityEntry_AnyModeFallbackUsesLowercaseRowForEveryCasing(t *testing.T) {
	s := testStore(t, nil)
	s.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
		{Model: "Embed-X", Provider: "azure", Mode: "embedding", MaxInputTokens: capabilityIntPtr(999)},
		{Model: "embed-x", Provider: "azure", Mode: "embedding", MaxInputTokens: capabilityIntPtr(100)},
	})

	for _, model := range []string{"embed-x", "Embed-X", "EMBED-X"} {
		entry := s.GetCapabilityEntry(model, schemas.Azure)
		if entry == nil || entry.MaxInputTokens == nil {
			t.Fatalf("%s: expected capability entry with max_input_tokens, got %+v", model, entry)
		}
		if *entry.MaxInputTokens != 100 {
			t.Fatalf("%s: expected max_input_tokens 100 from the lowercase row, got %d", model, *entry.MaxInputTokens)
		}
		row := s.Get(model, schemas.Azure, schemas.EmbeddingRequest)
		if row == nil || row.MaxInputTokens == nil || *row.MaxInputTokens != 100 {
			t.Fatalf("%s: capability entry and pricing row disagree: row %+v", model, row)
		}
	}
}

// The preferred-mode lookup (chat, responses, text completion) matches a row
// whose casing differs from the request, so max output tokens and model info
// resolve for it. The embedding row is what the any-mode scan would return if
// the chat lookup missed, so it proves the preferred-mode lookup answered.
func TestGetCapabilityEntry_PreferredModeMatchesAnyCase(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("Qwen3-235B-A22B", "azure", "chat"):      {Model: "Qwen3-235B-A22B", Provider: "azure", Mode: "chat", MaxOutputTokens: capabilityIntPtr(32000)},
		makeKeyNormalized("qwen3-235b-a22b", "azure", "embedding"): {Model: "qwen3-235b-a22b", Provider: "azure", Mode: "embedding", MaxOutputTokens: capabilityIntPtr(1)},
	})

	entry := s.GetCapabilityEntry("qwen3-235b-a22b", schemas.Azure)
	if entry == nil || entry.MaxOutputTokens == nil {
		t.Fatalf("expected capability entry with max_output_tokens, got %+v", entry)
	}
	if *entry.MaxOutputTokens != 32000 {
		t.Fatalf("expected max_output_tokens 32000, got %d", *entry.MaxOutputTokens)
	}
}

func TestGetCapabilityEntry_ResolvesAliasFamilyViaBaseModel(t *testing.T) {
	contextLengthChat := 128000

	s := testStore(t, nil)
	s.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
		{
			Model:           "gpt-4o-2024-08-06",
			BaseModel:       "gpt-4o",
			Provider:        "openai",
			Mode:            "responses",
			ContextLength:   capabilityIntPtr(64000),
			MaxOutputTokens: capabilityIntPtr(8000),
		},
		{
			Model:           "gpt-4o-2024-08-06",
			BaseModel:       "gpt-4o",
			Provider:        "openai",
			Mode:            "chat",
			ContextLength:   &contextLengthChat,
			MaxOutputTokens: capabilityIntPtr(16000),
		},
	})

	entry := s.GetCapabilityEntry("gpt-4o", schemas.OpenAI)
	if entry == nil {
		t.Fatal("expected capability entry for base-model alias")
	}
	if entry.Mode != "chat" {
		t.Fatalf("expected chat mode to win for alias family, got %q", entry.Mode)
	}
	if entry.ContextLength == nil || *entry.ContextLength != contextLengthChat {
		t.Fatalf("expected alias family context_length=%d, got %#v", contextLengthChat, entry.ContextLength)
	}
}

func TestGetCapabilityEntry_ResolvesProviderPrefixedAlias(t *testing.T) {
	s := testStore(t, nil)
	s.SetPricingRowsForTest([]configstoreTables.TableModelPricing{{
		Model:           "gpt-4o-2024-08-06",
		BaseModel:       "gpt-4o",
		Provider:        "openai",
		Mode:            "chat",
		ContextLength:   capabilityIntPtr(128000),
		MaxOutputTokens: capabilityIntPtr(16000),
	}})

	entry := s.GetCapabilityEntry("openai/gpt-4o", schemas.OpenAI)
	if entry == nil {
		t.Fatal("expected capability entry for provider-prefixed alias")
	}
	if entry.Mode != "chat" {
		t.Fatalf("expected chat mode for provider-prefixed alias, got %q", entry.Mode)
	}
}

func TestGetCapabilityEntry_PrefersLiteralMatchOverAliasFamily(t *testing.T) {
	literalContextLength := 32000
	aliasContextLength := 128000

	s := testStore(t, nil)
	fillTable(s.pricingData, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model:           "gpt-4o",
			BaseModel:       "gpt-4o",
			Provider:        "openai",
			Mode:            "chat",
			ContextLength:   &literalContextLength,
			MaxOutputTokens: capabilityIntPtr(4000),
		},
		makeKeyNormalized("gpt-4o-2024-08-06", "openai", "chat"): {
			Model:           "gpt-4o-2024-08-06",
			BaseModel:       "gpt-4o",
			Provider:        "openai",
			Mode:            "chat",
			ContextLength:   &aliasContextLength,
			MaxOutputTokens: capabilityIntPtr(16000),
		},
	})
	fillTable(s.baseModelIndex, map[string]string{
		"gpt-4o":            "gpt-4o",
		"gpt-4o-2024-08-06": "gpt-4o",
	})

	entry := s.GetCapabilityEntry("gpt-4o", schemas.OpenAI)
	if entry == nil {
		t.Fatal("expected literal capability entry")
	}
	if entry.ContextLength == nil || *entry.ContextLength != literalContextLength {
		t.Fatalf("expected literal match to win with context_length=%d, got %#v", literalContextLength, entry.ContextLength)
	}
}

func TestCapabilityFieldsRoundTripThroughPricingConversions(t *testing.T) {
	modality := "text"
	inputCost := float64(1)
	outputCost := float64(2)
	entry := Entry{
		BaseModel:    "gpt-4o",
		Provider:     "openai",
		Mode:         "chat",
		IsDeprecated: true,
		Options: Options{
			InputCostPerToken:  &inputCost,
			OutputCostPerToken: &outputCost,
		},
		ContextLength:   capabilityIntPtr(128000),
		MaxInputTokens:  capabilityIntPtr(64000),
		MaxOutputTokens: capabilityIntPtr(16000),
		Architecture: &schemas.Architecture{
			Modality: &modality,
		},
	}

	table := convertEntryToTablePricing("gpt-4o", entry)
	roundTrip := convertTablePricingToEntry(&table)

	if roundTrip.ContextLength == nil || *roundTrip.ContextLength != 128000 {
		t.Fatalf("expected context_length to round-trip, got %#v", roundTrip.ContextLength)
	}
	if roundTrip.MaxInputTokens == nil || *roundTrip.MaxInputTokens != 64000 {
		t.Fatalf("expected max_input_tokens to round-trip, got %#v", roundTrip.MaxInputTokens)
	}
	if roundTrip.MaxOutputTokens == nil || *roundTrip.MaxOutputTokens != 16000 {
		t.Fatalf("expected max_output_tokens to round-trip, got %#v", roundTrip.MaxOutputTokens)
	}
	if roundTrip.Architecture == nil || roundTrip.Architecture.Modality == nil || *roundTrip.Architecture.Modality != modality {
		t.Fatalf("expected architecture to round-trip, got %#v", roundTrip.Architecture)
	}
	if !roundTrip.IsDeprecated {
		t.Fatalf("expected is_deprecated to round-trip")
	}
}

// capabilityRows returns n chat rows for distinct openai models, followed by extra. It stands in
// for a synced datasheet, whose thousands of rows a fallback lookup must not walk.
func capabilityRows(n int, extra ...configstoreTables.TableModelPricing) []configstoreTables.TableModelPricing {
	rows := make([]configstoreTables.TableModelPricing, 0, n+len(extra))
	for i := range n {
		rows = append(rows, configstoreTables.TableModelPricing{
			Model:             fmt.Sprintf("filler-model-%d", i),
			Provider:          "openai",
			Mode:              "chat",
			InputCostPerToken: capabilityFloatPtr(1e-06),
			MaxOutputTokens:   capabilityIntPtr(4096),
		})
	}
	return append(rows, extra...)
}

// A lookup that falls past the preferred modes (a model with only non-chat rows, a family match,
// or no match at all) reads an index rather than walking the pricing table, so its allocations do
// not grow with the catalog.
func TestGetCapabilityEntry_FallbackLookupsDoNotWalkThePricingTable(t *testing.T) {
	s := testStore(t, nil)
	s.SetPricingRowsForTest(capabilityRows(2000,
		configstoreTables.TableModelPricing{Model: "embed-only", Provider: "openai", Mode: "embedding", MaxInputTokens: capabilityIntPtr(8192)},
		configstoreTables.TableModelPricing{Model: "fam-20250101", BaseModel: "fam", Provider: "openai", Mode: "chat", MaxOutputTokens: capabilityIntPtr(1024)},
	))

	for _, tc := range []struct {
		name  string
		model string
		found bool
	}{
		{"non-chat model", "embed-only", true},
		{"family match", "fam", true},
		{"unknown model", "no-such-model", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.GetCapabilityEntry(tc.model, schemas.OpenAI); (got != nil) != tc.found {
				t.Fatalf("GetCapabilityEntry(%q) = %+v, want found=%t", tc.model, got, tc.found)
			}
			allocs := testing.AllocsPerRun(20, func() { s.GetCapabilityEntry(tc.model, schemas.OpenAI) })
			if allocs > 16 {
				t.Fatalf("GetCapabilityEntry(%q) allocates %.0f times per call over 2,000 rows, want at most 16", tc.model, allocs)
			}
		})
	}
}

// The fallback lookups pick the same row as before for every shape they resolve: the
// alphabetically first mode of a model with no chat, responses or text-completion row, and across
// a family chat before responses before any other mode, then the alphabetically first key, on the
// requested provider only. A re-sync that drops rows is followed at once.
func TestGetCapabilityEntry_FallbacksFollowEveryRebuild(t *testing.T) {
	rows := []configstoreTables.TableModelPricing{
		{Model: "embed-a", Provider: "openai", Mode: "image_generation", MaxOutputTokens: capabilityIntPtr(2)},
		{Model: "embed-a", Provider: "openai", Mode: "embedding", MaxOutputTokens: capabilityIntPtr(1)},
		{Model: "fam-x-20250101", BaseModel: "fam-x", Provider: "anthropic", Mode: "embedding", MaxOutputTokens: capabilityIntPtr(10)},
		{Model: "fam-x-20250301", BaseModel: "fam-x", Provider: "anthropic", Mode: "responses", MaxOutputTokens: capabilityIntPtr(30)},
		{Model: "fam-x-20250401", BaseModel: "fam-x", Provider: "anthropic", Mode: "chat", MaxOutputTokens: capabilityIntPtr(40)},
		{Model: "fam-x-20250501", BaseModel: "fam-x", Provider: "openai", Mode: "chat", MaxOutputTokens: capabilityIntPtr(50)},
	}
	s := testStore(t, nil)
	s.SetPricingRowsForTest(capabilityRows(100, rows...))

	check := func(t *testing.T, model string, provider schemas.ModelProvider, wantMode string, wantMaxOutput int) {
		t.Helper()
		entry := s.GetCapabilityEntry(model, provider)
		if wantMode == "" {
			if entry != nil {
				t.Fatalf("GetCapabilityEntry(%q, %s) = %+v, want nil", model, provider, entry)
			}
			return
		}
		if entry == nil || entry.Mode != wantMode || entry.MaxOutputTokens == nil || *entry.MaxOutputTokens != wantMaxOutput {
			t.Fatalf("GetCapabilityEntry(%q, %s) = %+v, want mode %q with max_output_tokens %d", model, provider, entry, wantMode, wantMaxOutput)
		}
	}

	check(t, "embed-a", schemas.OpenAI, "embedding", 1)
	check(t, "EMBED-A", schemas.OpenAI, "embedding", 1)
	check(t, "fam-x", schemas.Anthropic, "chat", 40)
	check(t, "fam-x", schemas.OpenAI, "chat", 50)
	check(t, "fam-x", schemas.Gemini, "", 0)
	check(t, "no-such-model", schemas.OpenAI, "", 0)

	// Drop embed-a's embedding row and the family's chat rows.
	s.SetPricingRowsForTest(capabilityRows(100, rows[0], rows[2], rows[3]))
	check(t, "embed-a", schemas.OpenAI, "image_generation", 2)
	check(t, "fam-x", schemas.Anthropic, "responses", 30)
	check(t, "fam-x", schemas.OpenAI, "", 0)

	s.SetPricingRowsForTest(nil)
	check(t, "embed-a", schemas.OpenAI, "", 0)
	check(t, "fam-x", schemas.Anthropic, "", 0)
}

// A custom entry an override adds is found by the fallback lookup, and is gone once the override
// is deleted.
func TestGetCapabilityEntry_FollowsEntryOverrides(t *testing.T) {
	ctx := context.Background()
	s, cs, _ := newEntryOverrideStore(t, gpt4oDatasheet)

	if entry := s.GetCapabilityEntry("gpt-4o-embed", schemas.OpenAI); entry == nil || entry.Mode != "embedding" {
		t.Fatalf("GetCapabilityEntry(gpt-4o-embed) = %+v, want the embedding row", entry)
	}
	custom := saveEntryOverride(t, s, cs, configstoreTables.TableDatasheetOverride{
		Provider: "openai", Model: "my-embed", Mode: "embedding", IsCustom: true,
		PricingPatch: json.RawMessage(`{"input_cost_per_token": 2e-07}`),
	})
	entry := s.GetCapabilityEntry("my-embed", schemas.OpenAI)
	if entry == nil || entry.Mode != "embedding" || entry.InputCostPerToken == nil || *entry.InputCostPerToken != 2e-07 {
		t.Fatalf("GetCapabilityEntry(my-embed) = %+v, want the custom embedding row", entry)
	}

	s.DeleteEntryOverride(ctx, custom.ID)
	if entry := s.GetCapabilityEntry("my-embed", schemas.OpenAI); entry != nil {
		t.Fatalf("GetCapabilityEntry(my-embed) after delete = %+v, want nil", entry)
	}
}

// BenchmarkGetCapabilityEntry measures each lookup path over a catalog the size of a synced
// datasheet.
func BenchmarkGetCapabilityEntry(b *testing.B) {
	s := testStore(b, nil)
	s.SetPricingRowsForTest(capabilityRows(5000,
		configstoreTables.TableModelPricing{Model: "embed-only", Provider: "openai", Mode: "embedding", MaxInputTokens: capabilityIntPtr(8192)},
		configstoreTables.TableModelPricing{Model: "fam-20250101", BaseModel: "fam", Provider: "openai", Mode: "chat", MaxOutputTokens: capabilityIntPtr(1024)},
	))
	for _, bc := range []struct{ name, model string }{
		{"exact", "filler-model-42"},
		{"non_chat", "embed-only"},
		{"family", "fam"},
		{"miss", "no-such-model"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s.GetCapabilityEntry(bc.model, schemas.OpenAI)
			}
		})
	}
}

func capabilityFloatPtr(v float64) *float64 { return &v }

func capabilityIntPtr(v int) *int { return &v }

func capabilityBoolPtr(v bool) *bool { return &v }

// TestExtractSupportedParams_StopSpellings guards both datasheet spellings of the
// stop parameter. Anthropic rows use stop_sequences and Bedrock's Nova/Titan rows use
// the Converse camelCase stopSequences; compat's dropUnsupportedParams gates only on
// the neutral "stop", so a spelling that fails to map makes the model silently lose
// its stop sequences and run to end_turn.
func TestExtractSupportedParams_StopSpellings(t *testing.T) {
	for _, id := range []string{"stop", "stop_sequences", "stopSequences"} {
		t.Run(id, func(t *testing.T) {
			parsed := &schemas.ModelCapabilities{
				ModelParameters: []schemas.ModelParameterDescriptor{{ID: id}},
			}
			if got := extractSupportedParams(parsed); !slices.Contains(got, "stop") {
				t.Errorf("model_parameters id %q must yield supported param \"stop\", got %v", id, got)
			}
		})
	}
}

// TestExtractSupportedParams_NoModelParameters guards datasheet rows that
// declare capability flags but no model_parameters list (e.g.
// apac.anthropic.claude-sonnet-4-6 in the 2026-10-20 datasheet). Such a row
// must not shrink the allowlist to flags alone: compat's should_drop_params
// would strip max_tokens/temperature/top_p and the provider would silently
// substitute its own defaults. An undisclosed list means "unknown", not
// "unsupported".
func TestExtractSupportedParams_NoModelParameters(t *testing.T) {
	got := extractSupportedParams(&schemas.ModelCapabilities{
		SupportsFunctionCalling: capabilityBoolPtr(true),
	})
	for _, want := range []string{"temperature", "top_p", "stop", "max_tokens", "max_completion_tokens", "max_output_tokens", "tools"} {
		if !slices.Contains(got, want) {
			t.Errorf("expected supported params to contain %q for a row without model_parameters, got %v", want, got)
		}
	}

	// A row that does list model_parameters keeps its declared surface.
	declared := extractSupportedParams(&schemas.ModelCapabilities{
		ModelParameters: []schemas.ModelParameterDescriptor{{ID: "temperature"}},
	})
	if slices.Contains(declared, "top_p") {
		t.Errorf("expected top_p to stay undeclared for a row with a model_parameters list, got %v", declared)
	}

	// An explicit empty list declares an empty surface; only an absent (or
	// null) list falls back to the defaults.
	for _, tc := range []struct {
		row          string
		wantDefaults bool
	}{
		{`{"supports_function_calling": true}`, true},
		{`{"supports_function_calling": true, "model_parameters": null}`, true},
		{`{"supports_function_calling": true, "model_parameters": []}`, false},
	} {
		var caps schemas.ModelCapabilities
		if err := json.Unmarshal([]byte(tc.row), &caps); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.row, err)
		}
		got := extractSupportedParams(&caps)
		if slices.Contains(got, "temperature") != tc.wantDefaults {
			t.Errorf("row %s: expected default sampling params=%v, got %v", tc.row, tc.wantDefaults, got)
		}
	}
}

// TestExtractSupportedParams_WebSearch guards the two web-search keys: the
// model_parameters "web_search" id and the supports_web_search flag must each
// yield both web_search (responses-path tool) and web_search_options (chat-path
// param), so the compat plugin's drop checks match either way.
func TestExtractSupportedParams_WebSearch(t *testing.T) {
	webSearchParam := []schemas.ModelParameterDescriptor{{ID: "web_search"}}

	cases := []struct {
		name   string
		parsed *schemas.ModelCapabilities
	}{
		{
			name:   "web_search model parameter",
			parsed: &schemas.ModelCapabilities{ModelParameters: webSearchParam},
		},
		{
			name:   "supports_web_search flag",
			parsed: &schemas.ModelCapabilities{SupportsWebSearch: capabilityBoolPtr(true)},
		},
		{
			name: "both set",
			parsed: &schemas.ModelCapabilities{
				ModelParameters:   webSearchParam,
				SupportsWebSearch: capabilityBoolPtr(true),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractSupportedParams(tc.parsed)
			for _, want := range []string{"web_search", "web_search_options"} {
				if !slices.Contains(got, want) {
					t.Errorf("expected supported params to contain %q, got %v", want, got)
				}
			}
		})
	}
}

// TestExtractSupportedParams_WebSearchAbsent confirms neither key is added when
// the datasheet declares no web-search support, so the tool is still stripped
// for models that genuinely lack it.
func TestExtractSupportedParams_WebSearchAbsent(t *testing.T) {
	got := extractSupportedParams(&schemas.ModelCapabilities{SupportsWebSearch: capabilityBoolPtr(false)})
	for _, unexpected := range []string{"web_search", "web_search_options"} {
		if slices.Contains(got, unexpected) {
			t.Errorf("expected supported params to omit %q, got %v", unexpected, got)
		}
	}
}

// TestExtractSupportedParams_NoneReasoningEffort guards the
// supports_none_reasoning_effort flag: compat's dropUnsupportedParams uses it
// to decide whether to force reasoning.effort to "none" (vs. dropping
// reasoning entirely) for models that reason by default even when
// reasoning_effort is omitted.
func TestExtractSupportedParams_NoneReasoningEffort(t *testing.T) {
	if got := extractSupportedParams(&schemas.ModelCapabilities{SupportsNoneReasoningEffort: capabilityBoolPtr(true)}); !slices.Contains(got, "supports_none_reasoning_effort") {
		t.Errorf("expected supported params to contain \"supports_none_reasoning_effort\", got %v", got)
	}
	if got := extractSupportedParams(&schemas.ModelCapabilities{SupportsNoneReasoningEffort: capabilityBoolPtr(false)}); slices.Contains(got, "supports_none_reasoning_effort") {
		t.Errorf("expected supported params to omit \"supports_none_reasoning_effort\", got %v", got)
	}
	if got := extractSupportedParams(&schemas.ModelCapabilities{}); slices.Contains(got, "supports_none_reasoning_effort") {
		t.Errorf("expected supported params to omit \"supports_none_reasoning_effort\" when unset, got %v", got)
	}
}

// TestExtractSupportedParams_ReasoningSummaryFlags guards the per-value summary flags:
// each is listed unless the datasheet sets it explicitly false.
func TestExtractSupportedParams_ReasoningSummaryFlags(t *testing.T) {
	params := []string{"reasoning_summary_detailed", "reasoning_summary_concise", "reasoning_summary_auto"}
	got := extractSupportedParams(&schemas.ModelCapabilities{})
	for _, param := range params {
		if !slices.Contains(got, param) {
			t.Errorf("expected %q when unset, got %v", param, got)
		}
	}
	got = extractSupportedParams(&schemas.ModelCapabilities{
		SupportsReasoningSummaryDetailed: capabilityBoolPtr(false),
		SupportsReasoningSummaryConcise:  capabilityBoolPtr(false),
		SupportsReasoningSummaryAuto:     capabilityBoolPtr(false),
	})
	for _, param := range params {
		if slices.Contains(got, param) {
			t.Errorf("expected %q omitted when false, got %v", param, got)
		}
	}
}

func TestEntryUnmarshalJSON_DerivesModalities(t *testing.T) {
	cases := []struct {
		name       string
		json       string
		wantInput  []string
		wantOutput []string
	}{
		{"supports_vision", `{"provider":"openai","mode":"chat","supports_vision":true}`, []string{"text", "image"}, []string{"text"}},
		{"supported_input_modalities", `{"provider":"x","mode":"chat","supported_input_modalities":["text","image"]}`, []string{"text", "image"}, []string{"text"}},
		{"supported_modalities", `{"provider":"x","mode":"chat","supported_modalities":["Text"," image "]}`, []string{"text", "image"}, []string{"text"}},
		{"list_and_flags_union", `{"provider":"x","mode":"chat","supported_modalities":["text","image"],"supports_pdf_input":true,"supports_audio_input":true,"supports_video_input":true}`, []string{"text", "image", "audio", "video", "file"}, []string{"text"}},
		{"pdf_maps_to_file", `{"provider":"x","mode":"chat","supported_input_modalities":["text","pdf"]}`, []string{"text", "file"}, []string{"text"}},
		{"output_modalities", `{"provider":"x","mode":"chat","supported_output_modalities":["text","image","image"]}`, nil, []string{"text", "image"}},
		{"explicit_list_without_text", `{"provider":"azure","mode":"audio_transcription","supported_modalities":["audio"],"supported_output_modalities":["text"]}`, []string{"audio"}, []string{"text"}},
		{"video_generation_list", `{"provider":"x","mode":"video_generation","supported_modalities":["video"]}`, []string{"video"}, []string{"video"}},
		{"output_from_mode_image", `{"provider":"x","mode":"image_generation","supports_vision":true}`, []string{"text", "image"}, []string{"image"}},
		{"output_from_mode_embedding", `{"provider":"x","mode":"embedding","supported_modalities":["text","image"]}`, []string{"text", "image"}, []string{"embeddings"}},
		{"output_from_mode_unknown", `{"provider":"x","mode":"rerank","supports_vision":true}`, []string{"text", "image"}, nil},
		{"supports_audio_output", `{"provider":"openai","mode":"chat","supports_audio_input":true,"supports_audio_output":true}`, []string{"text", "audio"}, []string{"text", "audio"}},
		{"supports_audio_output_only", `{"provider":"bedrock","mode":"realtime","supports_audio_output":true}`, nil, []string{"text", "audio"}},
		{"unknown_modalities_dropped", `{"provider":"bedrock","mode":"chat","supported_modalities":["text","image"],"supported_output_modalities":["text","code"]}`, []string{"text", "image"}, []string{"text"}},
		{"text_only_list", `{"provider":"openai","mode":"chat","supports_vision":false,"supported_modalities":["text"]}`, []string{"text"}, []string{"text"}},
		{"false_flags_only", `{"provider":"openai","mode":"chat","supports_vision":false,"supports_audio_output":false}`, nil, nil},
		{"no_signal", `{"provider":"openai","mode":"chat"}`, nil, nil},
		{"explicit_architecture_wins", `{"provider":"x","mode":"chat","architecture":{"input_modalities":["text","audio"]},"supports_vision":true,"supported_output_modalities":["text"]}`, []string{"text", "audio"}, []string{"text"}},
		{"explicit_input_list_all_dropped", `{"provider":"x","mode":"chat","supported_input_modalities":["code"],"supports_audio_input":true}`, []string{"audio"}, []string{"text"}},
		{"explicit_output_list_all_dropped", `{"provider":"x","mode":"chat","supported_input_modalities":["audio"],"supported_output_modalities":["code"]}`, []string{"audio"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var e Entry
			if err := json.Unmarshal([]byte(tc.json), &e); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if tc.wantInput == nil && tc.wantOutput == nil {
				if e.Architecture != nil {
					t.Fatalf("Architecture = %+v, want nil", e.Architecture)
				}
				return
			}
			if e.Architecture == nil {
				t.Fatal("Architecture = nil, want derived modalities")
			}
			if !slices.Equal(e.Architecture.InputModalities, tc.wantInput) {
				t.Errorf("InputModalities = %v, want %v", e.Architecture.InputModalities, tc.wantInput)
			}
			if !slices.Equal(e.Architecture.OutputModalities, tc.wantOutput) {
				t.Errorf("OutputModalities = %v, want %v", e.Architecture.OutputModalities, tc.wantOutput)
			}
		})
	}
}
