package datasheet

import (
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type noOpLogger struct{}

func (noOpLogger) Debug(string, ...any)                   {}
func (noOpLogger) Info(string, ...any)                    {}
func (noOpLogger) Warn(string, ...any)                    {}
func (noOpLogger) Error(string, ...any)                   {}
func (noOpLogger) Fatal(string, ...any)                   {}
func (noOpLogger) SetLevel(schemas.LogLevel)              {}
func (noOpLogger) SetOutputType(schemas.LoggerOutputType) {}
func (noOpLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// newTestStore builds a minimal Store for unit tests. Callers seed pricingData
// directly and use SetOverrides for overrides.
func newTestStore(t testing.TB) *Store {
	t.Helper()
	s := testStore(t, nil)
	s.logger = noOpLogger{}
	return s
}

func TestCompilePricingPattern(t *testing.T) {
	tests := []struct {
		name      string
		matchType MatchType
		pattern   string
		wantKind  pricingPatternKind
		wantValue string
		wantError string
	}{
		{name: "exact", matchType: MatchTypeExact, pattern: " gpt-4o ", wantKind: pricingPatternExact, wantValue: "gpt-4o"},
		{name: "next line is whitespace", matchType: MatchTypeExact, pattern: "\u0085", wantError: "pattern is required"},
		{name: "byte order mark is literal", matchType: MatchTypeExact, pattern: "\ufeff", wantKind: pricingPatternExact, wantValue: "\ufeff"},
		{name: "prefix", matchType: MatchTypeWildcard, pattern: "gpt-4*", wantKind: pricingPatternPrefix, wantValue: "gpt-4"},
		{name: "suffix", matchType: MatchTypeWildcard, pattern: "*-free", wantKind: pricingPatternSuffix, wantValue: "-free"},
		{name: "contains", matchType: MatchTypeWildcard, pattern: "*sonnet*", wantKind: pricingPatternContains, wantValue: "sonnet"},
		{name: "all", matchType: MatchTypeWildcard, pattern: "*", wantKind: pricingPatternAll},
		{name: "missing wildcard", matchType: MatchTypeWildcard, pattern: "gpt-4o", wantError: "only at the beginning, end, or both ends"},
		{name: "interior wildcard", matchType: MatchTypeWildcard, pattern: "gpt-*-mini", wantError: "only at the beginning, end, or both ends"},
		{name: "repeated leading wildcard", matchType: MatchTypeWildcard, pattern: "**-free", wantError: "only at the beginning, end, or both ends"},
		{name: "repeated trailing wildcard", matchType: MatchTypeWildcard, pattern: "gpt-**", wantError: "only at the beginning, end, or both ends"},
		{name: "empty contains literal", matchType: MatchTypeWildcard, pattern: "**", wantError: "at least one non-wildcard character"},
		{name: "wildcard in exact", matchType: MatchTypeExact, pattern: "gpt-*", wantError: "must not contain wildcards"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, value, err := compilePricingPattern(tt.matchType, tt.pattern)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantKind, kind)
			assert.Equal(t, tt.wantValue, value)
		})
	}
}

func TestOverrideIsValid_WildcardPatterns(t *testing.T) {
	base := Override{
		ScopeKind:    ScopeKindGlobal,
		MatchType:    MatchTypeWildcard,
		RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest},
	}

	for _, pattern := range []string{"gpt-4*", "*-free", "*sonnet*", "*"} {
		t.Run(pattern, func(t *testing.T) {
			override := base
			override.Pattern = pattern
			require.NoError(t, override.IsValid())
		})
	}

	for _, pattern := range []string{"gpt-4o", "gpt-*-mini", "**-free", "gpt-**", "**"} {
		t.Run("invalid "+pattern, func(t *testing.T) {
			override := base
			override.Pattern = pattern
			require.Error(t, override.IsValid())
		})
	}
}

func TestGetPricing_WildcardBoundaryMatching(t *testing.T) {
	tests := []struct {
		name        string
		pattern     string
		model       string
		shouldMatch bool
	}{
		{name: "prefix matches", pattern: "gpt-4*", model: "gpt-4o-mini", shouldMatch: true},
		{name: "prefix does not match", pattern: "gpt-4*", model: "openai/gpt-4o", shouldMatch: false},
		{name: "suffix matches", pattern: "*-free", model: "nvidia/llama-free", shouldMatch: true},
		{name: "suffix matches case-insensitively", pattern: "*-FREE", model: "llama-Free", shouldMatch: true},
		{name: "suffix does not match", pattern: "*-free", model: "nvidia/llama-free-preview", shouldMatch: false},
		{name: "contains matches", pattern: "*sonnet*", model: "anthropic/claude-sonnet-4", shouldMatch: true},
		{name: "contains matches case-insensitively", pattern: "*Sonnet*", model: "Claude-SONNET-4", shouldMatch: true},
		{name: "contains does not match", pattern: "*sonnet*", model: "anthropic/claude-opus-4", shouldMatch: false},
		{name: "all matches", pattern: "*", model: "any/model", shouldMatch: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			s.pricingData.Put(makeKeyNormalized(tt.model, "openai", "chat"), configstoreTables.TableModelPricing{
				Model:             tt.model,
				Provider:          "openai",
				Mode:              "chat",
				InputCostPerToken: bifrost.Ptr(1.0),
			})
			providerID := "openai"
			require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{{
				ID:               "wildcard-override",
				ScopeKind:        string(ScopeKindProvider),
				ProviderID:       &providerID,
				MatchType:        string(MatchTypeWildcard),
				Pattern:          tt.pattern,
				RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
				PricingPatchJSON: `{"input_cost_per_token":9}`,
			}}))

			pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: tt.model}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
			require.NotNil(t, pricing)
			require.NotNil(t, pricing.InputCostPerToken)
			if tt.shouldMatch {
				assert.Equal(t, 9.0, *pricing.InputCostPerToken)
			} else {
				assert.Equal(t, 1.0, *pricing.InputCostPerToken)
			}
		})
	}
}

func BenchmarkResolvePricingWildcards(b *testing.B) {
	for _, tc := range []struct {
		name    string
		pattern string
		count   int
	}{
		{"none", "", 0},
		{"prefix", "gpt-4*", 100},
		{"suffix", "*-free", 100},
		{"contains", "*sonnet*", 100},
	} {
		b.Run(tc.name, func(b *testing.B) {
			overrides := make([]Override, tc.count)
			for i := range overrides {
				overrides[i] = Override{ScopeKind: ScopeKindGlobal, MatchType: MatchTypeWildcard, Pattern: tc.pattern}
			}
			data := buildCustomPricingData(overrides)
			b.ReportAllocs()
			for b.Loop() {
				data.resolve("llama-3.1-8b", "chat", LookupScopes{})
			}
		})
	}
}

func TestGetPricing_WildcardSpecificityUsesLiteralLengthThenAnchoring(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("gpt-4o-mini", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:             "gpt-4o-mini",
		Provider:          "openai",
		Mode:              "chat",
		InputCostPerToken: bifrost.Ptr(1.0),
	})

	providerID := "openai"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "contains",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "*gpt-4o*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":8}`,
		},
		{
			ID:               "prefix",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "gpt-4o*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":9}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o-mini"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 9.0, *pricing.InputCostPerToken)
}

func TestGetPricing_OverridePrecedenceExactWildcard(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("gpt-4o", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:              "gpt-4o",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})

	providerID := "openai"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "openai-override-0",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "gpt-*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":10}`,
		},
		{
			ID:               "openai-override-1",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":20}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 20.0, *pricing.InputCostPerToken)
}

func TestGetPricing_OverridePatternsMatchAnyCase(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("qwen3-coder", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:              "qwen3-coder",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})

	providerID := "openai"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "exact-mixed-case",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "Qwen3-Coder",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":20}`,
		},
		{
			ID:               "wildcard-mixed-case",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "QwQ-*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":30}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "qwen3-coder"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 20.0, *pricing.InputCostPerToken)

	// No catalog row: the override alone prices the request.
	pricing = s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "qwq-32b"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 30.0, *pricing.InputCostPerToken)

	catalog := s.CatalogPricingOverrides("QWEN3-CODER", "openai", "chat")
	assert.Equal(t, "exact-mixed-case", catalog.AppliedID)
	require.Len(t, catalog.Matching, 1)
}

func TestGetPricing_RequestTypeSpecificOverrideBeatsGeneric(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("gpt-4o", "openai", "responses"), configstoreTables.TableModelPricing{
		Model:              "gpt-4o",
		Provider:           "openai",
		Mode:               "responses",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})

	providerID := "openai"
	// "specific" is inserted first so it wins the first-insertion-wins tie-break
	// (see TestGetPricing_FirstInsertionWinsOnTie) once "generic" is also made
	// eligible to match the Responses mode below — otherwise "generic" would win
	// merely by being listed first, not because it's actually more specific.
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "openai-specific",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ResponsesRequest},
			PricingPatchJSON: `{"input_cost_per_token":15}`,
		},
		{
			ID:               "openai-generic",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ResponsesRequest},
			PricingPatchJSON: `{"input_cost_per_token":9}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ResponsesRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 15.0, *pricing.InputCostPerToken)
}

func TestGetPricing_AppliesOverrideAfterFallbackResolution(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("gpt-4o", "vertex", "chat"), configstoreTables.TableModelPricing{
		Model:              "gpt-4o",
		Provider:           "vertex",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})

	geminiProviderID := "gemini"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "gemini-override",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &geminiProviderID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":7}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "gemini", Model: "gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "gemini"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 7.0, *pricing.InputCostPerToken)
}

func TestGetPricing_DeploymentLookupUsesResolvedModelForOverrideMatching(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("dep-gpt4o", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:              "dep-gpt4o",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})

	providerID := "openai"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "resolved-model-override",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "dep-gpt4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":7}`,
		},
	}))

	// Override pattern matches the resolved model name ("dep-gpt4o"), not the
	// originally requested name ("gpt-4o"), because resolved model has priority.
	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o", ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "dep-gpt4o"}}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 7.0, *pricing.InputCostPerToken)
}

func TestGetPricing_FallbackUsesRequestedProviderForScopeMatching(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("gpt-4o", "vertex", "chat"), configstoreTables.TableModelPricing{
		Model:              "gpt-4o",
		Provider:           "vertex",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})

	geminiProviderID := "gemini"
	vertexProviderID := "vertex"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "gemini-provider-override",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &geminiProviderID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":5}`,
		},
		{
			ID:               "vertex-provider-override",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &vertexProviderID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":9}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "gemini", Model: "gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "gemini"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 5.0, *pricing.InputCostPerToken)
}

func TestGetPricing_ExactOverrideDoesNotMatchProviderPrefixedModel(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("openai/gpt-4o", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:              "openai/gpt-4o",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})

	providerID := "openai"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "openai-override-0",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":19}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "openai/gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 1.0, *pricing.InputCostPerToken)
}

func TestGetPricing_NoMatchingOverrideLeavesPricingUnchanged(t *testing.T) {
	s := newTestStore(t)
	baseCacheRead := 0.4
	s.pricingData.Put(makeKeyNormalized("gpt-4o", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:                   "gpt-4o",
		Provider:                "openai",
		Mode:                    "chat",
		InputCostPerToken:       bifrost.Ptr(1.0),
		OutputCostPerToken:      bifrost.Ptr(2.0),
		CacheReadInputTokenCost: &baseCacheRead,
	})

	providerID := "openai"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "openai-override-0",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "claude-*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":9}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	require.NotNil(t, pricing.OutputCostPerToken)
	assert.Equal(t, 1.0, *pricing.InputCostPerToken)
	assert.Equal(t, 2.0, *pricing.OutputCostPerToken)
	require.NotNil(t, pricing.CacheReadInputTokenCost)
	assert.Equal(t, 0.4, *pricing.CacheReadInputTokenCost)
}

func TestDeleteProviderOverrides_StopsApplying(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("gpt-4o", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:              "gpt-4o",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})
	s.pricingData.Put(makeKeyNormalized("gpt-4o-mini", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:              "gpt-4o-mini",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(3.0),
		OutputCostPerToken: bifrost.Ptr(4.0),
	})

	providerID := "openai"
	overrides := []configstoreTables.TablePricingOverride{
		{
			ID:               "openai-override-0",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":11}`,
		},
		{
			ID:               "openai-override-1",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o-mini",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":22}`,
		},
	}
	require.NoError(t, s.SetOverrides(overrides))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 11.0, *pricing.InputCostPerToken)

	// Removing the first override leaves the set without it.
	require.NoError(t, s.SetOverrides(overrides[1:]))

	pricing = s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 1.0, *pricing.InputCostPerToken)

	// The untouched override must still be applying its patch.
	pricing = s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o-mini"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 22.0, *pricing.InputCostPerToken)
}

func TestGetPricing_WildcardSpecificityLongerLiteralWins(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("gpt-4o-mini", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:              "gpt-4o-mini",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})

	providerID := "openai"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "openai-override-0",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "gpt-*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":5}`,
		},
		{
			ID:               "openai-override-1",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "gpt-4o*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":6}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o-mini"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 6.0, *pricing.InputCostPerToken)
}

func TestGetPricing_FirstInsertionWinsOnTie(t *testing.T) {
	s := newTestStore(t)
	s.pricingData.Put(makeKeyNormalized("gpt-4o-mini", "openai", "chat"), configstoreTables.TableModelPricing{
		Model:              "gpt-4o-mini",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	})

	providerID := "openai"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "a-override",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "gpt-4o*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":8}`,
		},
		{
			ID:               "b-override",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "gpt-4o*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":9}`,
		},
	}))

	pricing := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o-mini"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, pricing)
	require.NotNil(t, pricing.InputCostPerToken)
	assert.Equal(t, 8.0, *pricing.InputCostPerToken)
}

// A pricing override can set the regional processing uplifts, and a patch that
// names neither keeps the datasheet's values.
func TestPatchPricing_RegionalProcessingUplift(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		Model:                                "gpt-5.4",
		Provider:                             "openai",
		Mode:                                 "chat",
		RegionalProcessingUpliftMultiplierUS: bifrost.Ptr(1.1),
		RegionalProcessingUpliftMultiplierEU: bifrost.Ptr(1.1),
	}

	patched := patchPricing(base, Options{
		RegionalProcessingUpliftMultiplierUS: bifrost.Ptr(1.15),
		RegionalProcessingUpliftMultiplierEU: bifrost.Ptr(1.2),
	})
	require.NotNil(t, patched.RegionalProcessingUpliftMultiplierUS)
	assert.Equal(t, 1.15, *patched.RegionalProcessingUpliftMultiplierUS)
	require.NotNil(t, patched.RegionalProcessingUpliftMultiplierEU)
	assert.Equal(t, 1.2, *patched.RegionalProcessingUpliftMultiplierEU)

	untouched := patchPricing(base, Options{InputCostPerToken: bifrost.Ptr(0.000001)})
	require.NotNil(t, untouched.RegionalProcessingUpliftMultiplierUS)
	assert.Equal(t, 1.1, *untouched.RegionalProcessingUpliftMultiplierUS)
}

func TestPatchPricing_PartialPatchOnlyChangesSpecifiedFields(t *testing.T) {
	baseCacheRead := 0.4
	baseInputImage := 0.7
	base := configstoreTables.TableModelPricing{
		Model:                   "gpt-4o",
		Provider:                "openai",
		Mode:                    "chat",
		InputCostPerToken:       bifrost.Ptr(1.0),
		OutputCostPerToken:      bifrost.Ptr(2.0),
		CacheReadInputTokenCost: &baseCacheRead,
		InputCostPerImage:       &baseInputImage,
	}

	cacheRead := 0.9
	patched := patchPricing(base, Options{
		InputCostPerToken:       bifrost.Ptr(3.0),
		CacheReadInputTokenCost: &cacheRead,
	})

	require.NotNil(t, patched.InputCostPerToken)
	assert.Equal(t, 3.0, *patched.InputCostPerToken)
	require.NotNil(t, patched.CacheReadInputTokenCost)
	assert.Equal(t, 0.9, *patched.CacheReadInputTokenCost)

	require.NotNil(t, patched.OutputCostPerToken)
	assert.Equal(t, 2.0, *patched.OutputCostPerToken)
	require.NotNil(t, patched.InputCostPerImage)
	assert.Equal(t, 0.7, *patched.InputCostPerImage)
}

func TestPatchPricing_CostPerRequest(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		Model:    "gpt-4o",
		Provider: "openai",
		Mode:     "chat",
	}

	patched := patchPricing(base, Options{
		CostPerRequest: bifrost.Ptr(0.02),
	})

	require.NotNil(t, patched.CostPerRequest)
	assert.Equal(t, 0.02, *patched.CostPerRequest)
}

func TestPatchPricing_DeferredTierFields(t *testing.T) {
	base := configstoreTables.TableModelPricing{Model: "gemini-3.1-pro-preview", Provider: "vertex", Mode: "chat"}
	patched := patchPricing(base, Options{
		InputCostPerTokenDeferred:                      bifrost.Ptr(0.000001),
		OutputCostPerTokenDeferred:                     bifrost.Ptr(0.000006),
		InputCostPerTokenAbove200kTokensDeferred:       bifrost.Ptr(0.000002),
		OutputCostPerTokenAbove200kTokensDeferred:      bifrost.Ptr(0.000009),
		CacheReadInputTokenCostDeferred:                bifrost.Ptr(0.0000001),
		CacheReadInputTokenCostAbove200kTokensDeferred: bifrost.Ptr(0.0000002),
	})
	for name, got := range map[string]*float64{
		"input": patched.InputCostPerTokenDeferred, "output": patched.OutputCostPerTokenDeferred,
		"input_above_200k": patched.InputCostPerTokenAbove200kTokensDeferred, "output_above_200k": patched.OutputCostPerTokenAbove200kTokensDeferred,
		"cache_read": patched.CacheReadInputTokenCostDeferred, "cache_read_above_200k": patched.CacheReadInputTokenCostAbove200kTokensDeferred,
	} {
		require.NotNil(t, got, name)
	}
	assert.Equal(t, 0.000009, *patched.OutputCostPerTokenAbove200kTokensDeferred)
}

func TestPatchPricing_CostPerRequestZero(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		CostPerRequest: bifrost.Ptr(0.02),
	}
	patched := patchPricing(base, Options{
		CostPerRequest: bifrost.Ptr(0.0),
	})

	require.NotNil(t, patched.CostPerRequest)
	assert.Equal(t, 0.0, *patched.CostPerRequest)
}

func TestPatchPricing_MegapixelImageTiers(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		Model:    "prunaai/p-image-upscale",
		Provider: "replicate",
		Mode:     "image_generation",
	}

	patched := patchPricing(base, Options{
		OutputCostPerImageAbove4Megapixels:  bifrost.Ptr(0.01),
		OutputCostPerImageAbove8Megapixels:  bifrost.Ptr(0.02),
		OutputCostPerImageAbove16Megapixels: bifrost.Ptr(0.04),
		OutputCostPerImageAbove32Megapixels: bifrost.Ptr(0.06),
		OutputCostPerImageAbove64Megapixels: bifrost.Ptr(0.12),
	})

	require.NotNil(t, patched.OutputCostPerImageAbove4Megapixels)
	require.NotNil(t, patched.OutputCostPerImageAbove8Megapixels)
	require.NotNil(t, patched.OutputCostPerImageAbove16Megapixels)
	require.NotNil(t, patched.OutputCostPerImageAbove32Megapixels)
	require.NotNil(t, patched.OutputCostPerImageAbove64Megapixels)
	assert.Equal(t, 0.01, *patched.OutputCostPerImageAbove4Megapixels)
	assert.Equal(t, 0.02, *patched.OutputCostPerImageAbove8Megapixels)
	assert.Equal(t, 0.04, *patched.OutputCostPerImageAbove16Megapixels)
	assert.Equal(t, 0.06, *patched.OutputCostPerImageAbove32Megapixels)
	assert.Equal(t, 0.12, *patched.OutputCostPerImageAbove64Megapixels)
}

func TestApplyScopedOverrides_ScopePrecedence(t *testing.T) {
	s := newTestStore(t)

	providerScopeID := "openai"
	providerKeyScopeID := "provider-key-1"
	virtualKeyScopeID := "virtual-key-1"
	userScopeID := "user-1"

	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "global",
			ScopeKind:        string(ScopeKindGlobal),
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-5-nano",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":2}`,
		},
		{
			ID:               "provider",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerScopeID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-5-nano",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":3}`,
		},
		{
			ID:               "provider-key",
			ScopeKind:        string(ScopeKindProviderKey),
			ProviderKeyID:    &providerKeyScopeID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-5-nano",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":4}`,
		},
		{
			ID:               "virtual-key",
			ScopeKind:        string(ScopeKindVirtualKey),
			VirtualKeyID:     &virtualKeyScopeID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-5-nano",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":5}`,
		},
		{
			ID:               "user",
			ScopeKind:        string(ScopeKindUser),
			UserID:           &userScopeID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-5-nano",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":6}`,
		},
		{
			ID:               "user-provider",
			ScopeKind:        string(ScopeKindUserProvider),
			UserID:           &userScopeID,
			ProviderID:       &providerScopeID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-5-nano",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":7}`,
		},
		{
			ID:               "user-provider-key",
			ScopeKind:        string(ScopeKindUserProviderKey),
			UserID:           &userScopeID,
			ProviderID:       &providerScopeID,
			ProviderKeyID:    &providerKeyScopeID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-5-nano",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":8}`,
		},
	}))

	base := configstoreTables.TableModelPricing{
		Model:              "gpt-5-nano",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	}

	tests := []struct {
		name     string
		scopes   LookupScopes
		expected float64
	}{
		{
			name: "virtual key wins over the whole user family",
			scopes: LookupScopes{
				UserID:        userScopeID,
				VirtualKeyID:  virtualKeyScopeID,
				SelectedKeyID: providerKeyScopeID,
				Provider:      providerScopeID,
			},
			expected: 5.0,
		},
		{
			name: "user provider key wins when the virtual key does not match",
			scopes: LookupScopes{
				UserID:        userScopeID,
				VirtualKeyID:  "some-other-vk",
				SelectedKeyID: providerKeyScopeID,
				Provider:      providerScopeID,
			},
			expected: 8.0,
		},
		{
			name: "user provider wins when no provider key is selected",
			scopes: LookupScopes{
				UserID:   userScopeID,
				Provider: providerScopeID,
			},
			expected: 7.0,
		},
		{
			name: "user wins when only the user matches",
			scopes: LookupScopes{
				UserID: userScopeID,
			},
			expected: 6.0,
		},
		{
			name: "non-matching user falls through to provider key",
			scopes: LookupScopes{
				UserID:        "someone-else",
				SelectedKeyID: providerKeyScopeID,
				Provider:      providerScopeID,
			},
			expected: 4.0,
		},
		{
			name: "virtual key wins over provider key, provider and global",
			scopes: LookupScopes{
				VirtualKeyID:  virtualKeyScopeID,
				SelectedKeyID: providerKeyScopeID,
				Provider:      providerScopeID,
			},
			expected: 5.0,
		},
		{
			name: "provider key wins over provider and global",
			scopes: LookupScopes{
				SelectedKeyID: providerKeyScopeID,
				Provider:      providerScopeID,
			},
			expected: 4.0,
		},
		{
			name: "provider wins over global",
			scopes: LookupScopes{
				Provider: providerScopeID,
			},
			expected: 3.0,
		},
		{
			name:     "global applies when no narrower scope is provided",
			scopes:   LookupScopes{},
			expected: 2.0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			patched, applied := s.applyPricingOverrides("gpt-5-nano", schemas.ChatCompletionRequest, base, tc.scopes)
			require.True(t, applied)
			require.NotNil(t, patched.InputCostPerToken)
			assert.Equal(t, tc.expected, *patched.InputCostPerToken)
		})
	}
}

// TestOverrideIsValid_UserScopeKind covers the user scope kind contract:
// user_id is required, and no other scope identifier may accompany it, in
// either direction.
func TestOverrideIsValid_UserScopeKind(t *testing.T) {
	userID := "user-1"
	vkID := "virtual-key-1"

	valid := Override{
		ScopeKind:    ScopeKindUser,
		UserID:       &userID,
		MatchType:    MatchTypeExact,
		Pattern:      "gpt-5-nano",
		RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest},
	}
	require.NoError(t, valid.IsValid())

	missingUser := valid
	missingUser.UserID = nil
	require.ErrorContains(t, missingUser.IsValid(), "user_id is required")

	withVK := valid
	withVK.VirtualKeyID = &vkID
	require.ErrorContains(t, withVK.IsValid(), "only supports user_id")

	vkWithUser := Override{
		ScopeKind:    ScopeKindVirtualKey,
		VirtualKeyID: &vkID,
		UserID:       &userID,
		MatchType:    MatchTypeExact,
		Pattern:      "gpt-5-nano",
		RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest},
	}
	require.ErrorContains(t, vkWithUser.IsValid(), "only supports virtual_key_id")

	globalWithUser := Override{
		ScopeKind:    ScopeKindGlobal,
		UserID:       &userID,
		MatchType:    MatchTypeExact,
		Pattern:      "gpt-5-nano",
		RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest},
	}
	require.ErrorContains(t, globalWithUser.IsValid(), "must not include scope identifiers")

	providerID := "openai"
	providerKeyID := "provider-key-1"

	userProvider := Override{
		ScopeKind:    ScopeKindUserProvider,
		UserID:       &userID,
		ProviderID:   &providerID,
		MatchType:    MatchTypeExact,
		Pattern:      "gpt-5-nano",
		RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest},
	}
	require.NoError(t, userProvider.IsValid())

	userProviderMissingProvider := userProvider
	userProviderMissingProvider.ProviderID = nil
	require.ErrorContains(t, userProviderMissingProvider.IsValid(), "user_id and provider_id are required")

	userProviderWithVK := userProvider
	userProviderWithVK.VirtualKeyID = &vkID
	require.ErrorContains(t, userProviderWithVK.IsValid(), "does not support virtual_key_id or provider_key_id")

	userProviderKey := Override{
		ScopeKind:     ScopeKindUserProviderKey,
		UserID:        &userID,
		ProviderID:    &providerID,
		ProviderKeyID: &providerKeyID,
		MatchType:     MatchTypeExact,
		Pattern:       "gpt-5-nano",
		RequestTypes:  []schemas.RequestType{schemas.ChatCompletionRequest},
	}
	require.NoError(t, userProviderKey.IsValid())

	userProviderKeyMissingKey := userProviderKey
	userProviderKeyMissingKey.ProviderKeyID = nil
	require.ErrorContains(t, userProviderKeyMissingKey.IsValid(), "user_id, provider_id, and provider_key_id are required")

	userProviderKeyWithVK := userProviderKey
	userProviderKeyWithVK.VirtualKeyID = &vkID
	require.ErrorContains(t, userProviderKeyWithVK.IsValid(), "does not support virtual_key_id")
}

func TestCatalogPricingOverrides_ProviderBeatsGlobal(t *testing.T) {
	s := newTestStore(t)
	providerID := "openai"

	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "global",
			Name:             "Global",
			ScopeKind:        string(ScopeKindGlobal),
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":2}`,
		},
		{
			ID:               "provider",
			Name:             "Provider",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":3}`,
		},
	}))

	result := s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "chat")
	assert.Equal(t, "provider", result.AppliedID)
	require.NotNil(t, result.AppliedPatch)
	require.NotNil(t, result.AppliedPatch.InputCostPerToken)
	assert.Equal(t, 3.0, *result.AppliedPatch.InputCostPerToken)

	require.Len(t, result.Matching, 2)
	assert.Equal(t, "provider", result.Matching[0].ID, "provider scope sorts before global")
	assert.Equal(t, "global", result.Matching[1].ID)
}

func TestCatalogPricingOverrides_IgnoresMismatchedProvider(t *testing.T) {
	s := newTestStore(t)
	anthropicID := "anthropic"

	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "anthropic-only",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &anthropicID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":3}`,
		},
	}))

	result := s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "chat")
	assert.Empty(t, result.AppliedID)
	assert.Nil(t, result.AppliedPatch)
	assert.Empty(t, result.Matching)
}

func TestCatalogPricingOverrides_NonGlobalScopesAreInformationalOnly(t *testing.T) {
	s := newTestStore(t)
	providerID := "openai"
	providerKeyID := "provider-key-1"
	virtualKeyID := "virtual-key-1"
	userID := "user-1"

	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "virtual-key",
			ScopeKind:        string(ScopeKindVirtualKey),
			VirtualKeyID:     &virtualKeyID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":5}`,
		},
		{
			ID:               "user-provider",
			ScopeKind:        string(ScopeKindUserProvider),
			UserID:           &userID,
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":7}`,
		},
		{
			// provider_key scope carries no provider_id, so it can't be
			// provider-filtered — it must still surface informationally.
			ID:               "provider-key",
			ScopeKind:        string(ScopeKindProviderKey),
			ProviderKeyID:    &providerKeyID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":4}`,
		},
	}))

	result := s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "chat")
	assert.Empty(t, result.AppliedID, "no global/provider scoped override exists")
	assert.Nil(t, result.AppliedPatch)

	ids := make([]string, 0, len(result.Matching))
	for _, o := range result.Matching {
		ids = append(ids, o.ID)
	}
	assert.Equal(t, []string{"virtual-key", "user-provider", "provider-key"}, ids)
}

func TestCatalogPricingOverrides_WildcardLongestPrefixWins(t *testing.T) {
	s := newTestStore(t)

	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "broad",
			ScopeKind:        string(ScopeKindGlobal),
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "gpt-*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":1}`,
		},
		{
			ID:               "narrow",
			ScopeKind:        string(ScopeKindGlobal),
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "gpt-4*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":2}`,
		},
	}))

	result := s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "chat")
	assert.Equal(t, "narrow", result.AppliedID)
	require.Len(t, result.Matching, 2)
	assert.Equal(t, "narrow", result.Matching[0].ID)
	assert.Equal(t, "gpt-4*", result.Matching[0].Pattern, "un-stripped pattern is reported")

	// A model only the broad pattern covers.
	other := s.CatalogPricingOverrides("gpt-5-nano", schemas.OpenAI, "chat")
	assert.Equal(t, "broad", other.AppliedID)
	require.Len(t, other.Matching, 1)
}

func TestCatalogPricingOverrides_BoundaryWildcardOrdering(t *testing.T) {
	s := newTestStore(t)

	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "contains",
			ScopeKind:        string(ScopeKindGlobal),
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "*gpt-4o*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":1}`,
		},
		{
			ID:               "prefix",
			ScopeKind:        string(ScopeKindGlobal),
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "gpt-4o*",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":2}`,
		},
		{
			ID:               "suffix",
			ScopeKind:        string(ScopeKindGlobal),
			MatchType:        string(MatchTypeWildcard),
			Pattern:          "*-mini",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":3}`,
		},
	}))

	result := s.CatalogPricingOverrides("gpt-4o-mini", schemas.OpenAI, "chat")
	assert.Equal(t, "prefix", result.AppliedID)
	require.Len(t, result.Matching, 3)
	assert.Equal(t, []string{"prefix", "contains", "suffix"}, []string{
		result.Matching[0].ID,
		result.Matching[1].ID,
		result.Matching[2].ID,
	})
}

func TestCatalogPricingOverrides_ModeFilteringAppliesToWinnerOnly(t *testing.T) {
	s := newTestStore(t)

	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "embedding-only",
			ScopeKind:        string(ScopeKindGlobal),
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.EmbeddingRequest},
			PricingPatchJSON: `{"input_cost_per_token":9}`,
		},
	}))

	chat := s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "chat")
	assert.Empty(t, chat.AppliedID)
	assert.Nil(t, chat.AppliedPatch)
	require.Len(t, chat.Matching, 1, "listed informationally even though the mode differs")
	assert.Equal(t, "embedding-only", chat.Matching[0].ID)

	embedding := s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "embedding")
	assert.Equal(t, "embedding-only", embedding.AppliedID)
	require.NotNil(t, embedding.AppliedPatch)
}

func TestCatalogPricingOverrides_EmptyStore(t *testing.T) {
	s := newTestStore(t)
	assert.Equal(t, CatalogPricingOverrides{}, s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "chat"))

	require.NoError(t, s.SetOverrides(nil))
	assert.Equal(t, CatalogPricingOverrides{}, s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "chat"))
}

// Callers must not be able to reach through the returned result into the
// pointers the runtime lookup structure prices requests with.
func TestCatalogPricingOverrides_ReturnsDeepCopies(t *testing.T) {
	s := newTestStore(t)
	providerID := "openai"

	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "provider",
			Name:             "Provider",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-4o",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":3}`,
		},
	}))

	result := s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "chat")
	require.NotNil(t, result.AppliedPatch)
	require.NotNil(t, result.AppliedPatch.InputCostPerToken)
	require.Len(t, result.Matching, 1)
	require.NotNil(t, result.Matching[0].ProviderID)
	require.Len(t, result.Matching[0].RequestTypes, 1)
	require.NotNil(t, result.Matching[0].Options.InputCostPerToken)

	// A caller mutating what it was handed.
	*result.AppliedPatch.InputCostPerToken = 999
	*result.Matching[0].Options.InputCostPerToken = 999
	*result.Matching[0].ProviderID = "mutated"
	result.Matching[0].RequestTypes[0] = schemas.EmbeddingRequest

	fresh := s.CatalogPricingOverrides("gpt-4o", schemas.OpenAI, "chat")
	require.NotNil(t, fresh.AppliedPatch)
	require.NotNil(t, fresh.AppliedPatch.InputCostPerToken)
	assert.Equal(t, 3.0, *fresh.AppliedPatch.InputCostPerToken, "applied patch must survive a caller mutating a prior result")
	require.Len(t, fresh.Matching, 1)
	require.NotNil(t, fresh.Matching[0].Options.InputCostPerToken)
	assert.Equal(t, 3.0, *fresh.Matching[0].Options.InputCostPerToken)
	require.NotNil(t, fresh.Matching[0].ProviderID)
	assert.Equal(t, "openai", *fresh.Matching[0].ProviderID)
	assert.Equal(t, []schemas.RequestType{schemas.ChatCompletionRequest}, fresh.Matching[0].RequestTypes)

	// The request-pricing path reads the same entries the catalog view exposed.
	// Scope with a literal, not providerID — the override holds &providerID, so
	// the mutation above would otherwise rewrite this lookup's own input.
	priced, ok := s.applyPricingOverrides("gpt-4o", schemas.ChatCompletionRequest,
		configstoreTables.TableModelPricing{}, LookupScopes{Provider: "openai"})
	require.True(t, ok)
	require.NotNil(t, priced.InputCostPerToken)
	assert.Equal(t, 3.0, *priced.InputCostPerToken, "runtime pricing must survive a caller mutating a catalog result")
}

func TestPatchPricing_InputCostPerQuery(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		Model:    "rerank-v3.5",
		Provider: "cohere",
		Mode:     "rerank",
	}

	patched := patchPricing(base, Options{
		InputCostPerQuery: bifrost.Ptr(0.002),
	})

	require.NotNil(t, patched.InputCostPerQuery)
	assert.Equal(t, 0.002, *patched.InputCostPerQuery)
}

func TestPatchPricing_WebSearchCostPerRequest(t *testing.T) {
	base := configstoreTables.TableModelPricing{Model: "claude-haiku-4-5", Provider: "anthropic", Mode: "chat"}

	patched := patchPricing(base, Options{WebSearchCostPerRequest: bifrost.Ptr(0.01)})
	require.NotNil(t, patched.WebSearchCostPerRequest)
	assert.Equal(t, 0.01, *patched.WebSearchCostPerRequest)
}

func TestPatchPricing_SizeAndQualityImageRates(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		Model:    "gpt-image-1",
		Provider: "openai",
		Mode:     "image_generation",
		OutputCostPerImageAbove1024x1024PixelsHighQuality: bifrost.Ptr(0.133),
		OutputCostPerImageAbove1024x1536Pixels:            bifrost.Ptr(0.013),
	}

	patched := patchPricing(base, Options{
		OutputCostPerImageAbove1024x1536Pixels:                bifrost.Ptr(0.015),
		OutputCostPerImageAbove1536x1024Pixels:                bifrost.Ptr(0.016),
		OutputCostPerImageAbove1024x1024PixelsLowQuality:      bifrost.Ptr(0.009),
		OutputCostPerImageAbove1024x1536PixelsLowQuality:      bifrost.Ptr(0.013),
		OutputCostPerImageAbove1536x1024PixelsLowQuality:      bifrost.Ptr(0.013),
		OutputCostPerImageAbove1024x1024PixelsMediumQuality:   bifrost.Ptr(0.034),
		OutputCostPerImageAbove1024x1536PixelsMediumQuality:   bifrost.Ptr(0.05),
		OutputCostPerImageAbove1536x1024PixelsMediumQuality:   bifrost.Ptr(0.05),
		OutputCostPerImageAbove1024x1536PixelsHighQuality:     bifrost.Ptr(0.2),
		OutputCostPerImageAbove1536x1024PixelsHighQuality:     bifrost.Ptr(0.2),
		OutputCostPerImageAbove1024x1024PixelsStandardQuality: bifrost.Ptr(0.009),
		OutputCostPerImageAbove1024x1536PixelsStandardQuality: bifrost.Ptr(0.013),
		OutputCostPerImageAbove1536x1024PixelsStandardQuality: bifrost.Ptr(0.013),
	})

	assert.Equal(t, 0.015, *patched.OutputCostPerImageAbove1024x1536Pixels)
	assert.Equal(t, 0.016, *patched.OutputCostPerImageAbove1536x1024Pixels)
	assert.Equal(t, 0.009, *patched.OutputCostPerImageAbove1024x1024PixelsLowQuality)
	assert.Equal(t, 0.013, *patched.OutputCostPerImageAbove1024x1536PixelsLowQuality)
	assert.Equal(t, 0.013, *patched.OutputCostPerImageAbove1536x1024PixelsLowQuality)
	assert.Equal(t, 0.034, *patched.OutputCostPerImageAbove1024x1024PixelsMediumQuality)
	assert.Equal(t, 0.05, *patched.OutputCostPerImageAbove1024x1536PixelsMediumQuality)
	assert.Equal(t, 0.05, *patched.OutputCostPerImageAbove1536x1024PixelsMediumQuality)
	assert.Equal(t, 0.2, *patched.OutputCostPerImageAbove1024x1536PixelsHighQuality)
	assert.Equal(t, 0.2, *patched.OutputCostPerImageAbove1536x1024PixelsHighQuality)
	assert.Equal(t, 0.009, *patched.OutputCostPerImageAbove1024x1024PixelsStandardQuality)
	assert.Equal(t, 0.013, *patched.OutputCostPerImageAbove1024x1536PixelsStandardQuality)
	assert.Equal(t, 0.013, *patched.OutputCostPerImageAbove1536x1024PixelsStandardQuality)

	// Unpatched fields keep their base values.
	assert.Equal(t, 0.133, *patched.OutputCostPerImageAbove1024x1024PixelsHighQuality)
}

func TestPatchPricing_VideoResolutionBandRates(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		Model:                       "sora-2-pro",
		Provider:                    "openai",
		Mode:                        "video_generation",
		OutputCostPerVideoPerSecond: bifrost.Ptr(0.30),
	}

	patched := patchPricing(base, Options{
		OutputCostPerVideoPerSecond480p:  bifrost.Ptr(0.10),
		OutputCostPerVideoPerSecond720p:  bifrost.Ptr(0.30),
		OutputCostPerVideoPerSecond1024p: bifrost.Ptr(0.50),
		OutputCostPerVideoPerSecond1080p: bifrost.Ptr(0.70),
		OutputCostPerVideoPerSecond4k:    bifrost.Ptr(0.60),
	})

	assert.Equal(t, 0.10, *patched.OutputCostPerVideoPerSecond480p)
	assert.Equal(t, 0.30, *patched.OutputCostPerVideoPerSecond720p)
	assert.Equal(t, 0.50, *patched.OutputCostPerVideoPerSecond1024p)
	assert.Equal(t, 0.70, *patched.OutputCostPerVideoPerSecond1080p)
	assert.Equal(t, 0.60, *patched.OutputCostPerVideoPerSecond4k)

	// Unpatched fields keep their base values.
	assert.Equal(t, 0.30, *patched.OutputCostPerVideoPerSecond)
}

func TestPatchPricing_VideoTokenRate(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		Model:                   "dreamina-seedance-2-0-260128",
		Provider:                "byteplus",
		Mode:                    "video_generation",
		OutputCostPerVideoToken: bifrost.Ptr(0.000007),
	}

	patched := patchPricing(base, Options{OutputCostPerVideoToken: bifrost.Ptr(0.0000077)})

	require.NotNil(t, patched.OutputCostPerVideoToken)
	assert.Equal(t, 0.0000077, *patched.OutputCostPerVideoToken)
}

func TestPatchPricing_CacheCreationAbove12hrFields(t *testing.T) {
	base := configstoreTables.TableModelPricing{Model: "gpt-5.6-sol", Provider: "openai", Mode: "chat"}
	patched := patchPricing(base, Options{
		CacheCreationInputTokenCostAbove12hr:                         bifrost.Ptr(0.00001),
		CacheCreationInputTokenCostAbove12hrAbove272kTokens:          bifrost.Ptr(0.00002),
		CacheCreationInputTokenCostAbove12hrPriority:                 bifrost.Ptr(0.00002),
		CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority:  bifrost.Ptr(0.00004),
		CacheCreationInputTokenCostAbove12hrFlex:                     bifrost.Ptr(0.000005),
		CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex:      bifrost.Ptr(0.00001),
		CacheCreationInputTokenCostAbove12hrUltrafast:                bifrost.Ptr(0.00015),
		CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast: bifrost.Ptr(0.0003),
	})
	require.NotNil(t, patched.CacheCreationInputTokenCostAbove12hrUltrafast)
	require.NotNil(t, patched.CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast)
	for name, got := range map[string]*float64{
		"base":       patched.CacheCreationInputTokenCostAbove12hr,
		"above_272k": patched.CacheCreationInputTokenCostAbove12hrAbove272kTokens, "priority": patched.CacheCreationInputTokenCostAbove12hrPriority,
		"above_272k_priority": patched.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority, "flex": patched.CacheCreationInputTokenCostAbove12hrFlex,
		"flex_above_272k": patched.CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex,
	} {
		assert.NotNil(t, got, name)
	}
	assert.Equal(t, 0.00004, *patched.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority)
}

// TestPatchPricing_TimeOfDayFields covers the two peak/off-peak fields. The
// multiplier rides the *float64 loop; PeakHours is patched separately because
// it is a struct pointer, so both paths need pinning.
func TestPatchPricing_TimeOfDayFields(t *testing.T) {
	baseSchedule := &configstoreTables.PeakHoursSchedule{
		Timezone: "UTC",
		Windows: []configstoreTables.PeakHoursWindow{
			{Days: []int{1, 2, 3, 4, 5}, Start: "01:00", End: "04:00"},
		},
	}
	base := configstoreTables.TableModelPricing{
		Model:                 "deepseek-v4-flash",
		Provider:              "deepseek",
		Mode:                  "chat",
		OffPeakCostMultiplier: bifrost.Ptr(0.5),
		PeakHours:             baseSchedule,
	}

	t.Run("both fields overridden", func(t *testing.T) {
		newSchedule := &configstoreTables.PeakHoursSchedule{
			Timezone: "Asia/Shanghai",
			Windows: []configstoreTables.PeakHoursWindow{
				{Days: []int{0, 6}, Start: "09:00", End: "18:00"},
			},
		}
		patched := patchPricing(base, Options{
			OffPeakCostMultiplier: bifrost.Ptr(0.75),
			PeakHours:             newSchedule,
		})
		require.NotNil(t, patched.OffPeakCostMultiplier)
		assert.Equal(t, 0.75, *patched.OffPeakCostMultiplier)
		require.NotNil(t, patched.PeakHours)
		assert.Equal(t, "Asia/Shanghai", patched.PeakHours.Timezone)
		assert.Len(t, patched.PeakHours.Windows, 1)
	})

	t.Run("multiplier only keeps the datasheet schedule", func(t *testing.T) {
		patched := patchPricing(base, Options{OffPeakCostMultiplier: bifrost.Ptr(0.9)})
		require.NotNil(t, patched.OffPeakCostMultiplier)
		assert.Equal(t, 0.9, *patched.OffPeakCostMultiplier)
		require.NotNil(t, patched.PeakHours)
		assert.Equal(t, "UTC", patched.PeakHours.Timezone)
	})

	t.Run("empty override leaves both intact", func(t *testing.T) {
		patched := patchPricing(base, Options{})
		require.NotNil(t, patched.OffPeakCostMultiplier)
		assert.Equal(t, 0.5, *patched.OffPeakCostMultiplier)
		require.NotNil(t, patched.PeakHours)
		assert.Equal(t, "UTC", patched.PeakHours.Timezone)
	})

	t.Run("base is not mutated", func(t *testing.T) {
		_ = patchPricing(base, Options{
			OffPeakCostMultiplier: bifrost.Ptr(0.1),
			PeakHours:             &configstoreTables.PeakHoursSchedule{Timezone: "UTC"},
		})
		assert.Equal(t, 0.5, *base.OffPeakCostMultiplier)
		assert.Same(t, baseSchedule, base.PeakHours)
	})
}

func TestPatchPricing_UltrafastAbove272kRates(t *testing.T) {
	base := configstoreTables.TableModelPricing{Model: "gpt-6-astra", Provider: "openai", Mode: "responses"}

	patched := patchPricing(base, Options{
		InputCostPerTokenAbove272kTokensUltrafast:           bifrost.Ptr(0.00012),
		OutputCostPerTokenAbove272kTokensUltrafast:          bifrost.Ptr(0.00045),
		CacheReadInputTokenCostAbove272kTokensUltrafast:     bifrost.Ptr(0.000012),
		CacheCreationInputTokenCostAbove272kTokensUltrafast: bifrost.Ptr(0.00015),
	})
	require.NotNil(t, patched.InputCostPerTokenAbove272kTokensUltrafast)
	assert.Equal(t, 0.00012, *patched.InputCostPerTokenAbove272kTokensUltrafast)
	require.NotNil(t, patched.OutputCostPerTokenAbove272kTokensUltrafast)
	assert.Equal(t, 0.00045, *patched.OutputCostPerTokenAbove272kTokensUltrafast)
	require.NotNil(t, patched.CacheReadInputTokenCostAbove272kTokensUltrafast)
	assert.Equal(t, 0.000012, *patched.CacheReadInputTokenCostAbove272kTokensUltrafast)
	require.NotNil(t, patched.CacheCreationInputTokenCostAbove272kTokensUltrafast)
	assert.Equal(t, 0.00015, *patched.CacheCreationInputTokenCostAbove272kTokensUltrafast)
}

func TestPatchPricing_PriorityAbove272kCacheCreationRate(t *testing.T) {
	base := configstoreTables.TableModelPricing{Model: "gpt-6-astra", Provider: "openai", Mode: "responses",
		CacheCreationInputTokenCostPriority: bifrost.Ptr(0.000025)}

	patched := patchPricing(base, Options{
		CacheCreationInputTokenCostAbove272kTokensPriority: bifrost.Ptr(0.00005),
	})
	require.NotNil(t, patched.CacheCreationInputTokenCostAbove272kTokensPriority)
	assert.Equal(t, 0.00005, *patched.CacheCreationInputTokenCostAbove272kTokensPriority)
	// Untouched sibling survives the patch.
	require.NotNil(t, patched.CacheCreationInputTokenCostPriority)
	assert.Equal(t, 0.000025, *patched.CacheCreationInputTokenCostPriority)
}

func TestPatchPricing_Above100kRates(t *testing.T) {
	base := configstoreTables.TableModelPricing{Model: "claude-haiku-5-5", Provider: "anthropic", Mode: "chat",
		InputCostPerToken: new(1e-07)}

	patched := patchPricing(base, Options{
		InputCostPerTokenAbove100kTokens:                   new(5e-07),
		OutputCostPerTokenAbove100kTokens:                  new(2.5e-06),
		CacheCreationInputTokenCostAbove100kTokens:         new(6.25e-07),
		CacheReadInputTokenCostAbove100kTokens:             new(5e-08),
		CacheCreationInputTokenCostAbove1hrAbove100kTokens: new(1e-06),
	})
	require.NotNil(t, patched.InputCostPerTokenAbove100kTokens)
	assert.Equal(t, 5e-07, *patched.InputCostPerTokenAbove100kTokens)
	require.NotNil(t, patched.OutputCostPerTokenAbove100kTokens)
	assert.Equal(t, 2.5e-06, *patched.OutputCostPerTokenAbove100kTokens)
	require.NotNil(t, patched.CacheCreationInputTokenCostAbove100kTokens)
	assert.Equal(t, 6.25e-07, *patched.CacheCreationInputTokenCostAbove100kTokens)
	require.NotNil(t, patched.CacheReadInputTokenCostAbove100kTokens)
	assert.Equal(t, 5e-08, *patched.CacheReadInputTokenCostAbove100kTokens)
	require.NotNil(t, patched.CacheCreationInputTokenCostAbove1hrAbove100kTokens)
	assert.Equal(t, 1e-06, *patched.CacheCreationInputTokenCostAbove1hrAbove100kTokens)
	// Untouched base rate survives the patch.
	require.NotNil(t, patched.InputCostPerToken)
	assert.Equal(t, 1e-07, *patched.InputCostPerToken)
}

// TestPatchPricing_DecisionRatesPassThrough pins that the decision rates in an
// override patch land on the pricing row, and leave the plain rates alone.
func TestPatchPricing_DecisionRatesPassThrough(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(1.0),
		OutputCostPerToken: bifrost.Ptr(2.0),
	}

	patched := patchPricing(base, Options{
		InputCostPerTokenDecisions:  bifrost.Ptr(0.1),
		OutputCostPerTokenDecisions: bifrost.Ptr(0.2),
	})

	require.NotNil(t, patched.InputCostPerTokenDecisions)
	require.NotNil(t, patched.OutputCostPerTokenDecisions)
	assert.Equal(t, 0.1, *patched.InputCostPerTokenDecisions)
	assert.Equal(t, 0.2, *patched.OutputCostPerTokenDecisions)
	assert.Equal(t, 1.0, *patched.InputCostPerToken)
	assert.Equal(t, 2.0, *patched.OutputCostPerToken)
}

func TestPatchPricing_VoiceLiveRates(t *testing.T) {
	base := configstoreTables.TableModelPricing{
		Model:    "gpt-realtime",
		Provider: "azure",
		Mode:     "responses",
	}

	patched := patchPricing(base, Options{
		InputCostPerTokenVoiceLive:                     bifrost.Ptr(0.000004),
		OutputCostPerTokenVoiceLive:                    bifrost.Ptr(0.000016),
		CacheReadInputTokenCostVoiceLive:               bifrost.Ptr(0.0000004),
		InputCostPerAudioTokenVoiceLive:                bifrost.Ptr(0.000032),
		OutputCostPerAudioTokenVoiceLive:               bifrost.Ptr(0.000064),
		InputCostPerStandardSpeechAudioTokenVoiceLive:  bifrost.Ptr(0.000017),
		OutputCostPerStandardSpeechAudioTokenVoiceLive: bifrost.Ptr(0.000031),
		InputCostPerCustomSpeechAudioTokenVoiceLive:    bifrost.Ptr(0.00004),
		OutputCostPerCustomSpeechAudioTokenVoiceLive:   bifrost.Ptr(0.000055),
		OutputCostPerAvatarSecond:                      bifrost.Ptr(0.50 / 60),
		OutputCostPerCustomAvatarSecond:                bifrost.Ptr(0.60 / 60),
	})

	require.NotNil(t, patched.InputCostPerTokenVoiceLive)
	require.NotNil(t, patched.OutputCostPerTokenVoiceLive)
	require.NotNil(t, patched.CacheReadInputTokenCostVoiceLive)
	require.NotNil(t, patched.InputCostPerAudioTokenVoiceLive)
	require.NotNil(t, patched.OutputCostPerAudioTokenVoiceLive)
	require.NotNil(t, patched.InputCostPerStandardSpeechAudioTokenVoiceLive)
	require.NotNil(t, patched.OutputCostPerStandardSpeechAudioTokenVoiceLive)
	require.NotNil(t, patched.InputCostPerCustomSpeechAudioTokenVoiceLive)
	require.NotNil(t, patched.OutputCostPerCustomSpeechAudioTokenVoiceLive)
	assert.Equal(t, 0.000004, *patched.InputCostPerTokenVoiceLive)
	assert.Equal(t, 0.000016, *patched.OutputCostPerTokenVoiceLive)
	assert.Equal(t, 0.0000004, *patched.CacheReadInputTokenCostVoiceLive)
	assert.Equal(t, 0.000032, *patched.InputCostPerAudioTokenVoiceLive)
	assert.Equal(t, 0.000064, *patched.OutputCostPerAudioTokenVoiceLive)
	assert.Equal(t, 0.000017, *patched.InputCostPerStandardSpeechAudioTokenVoiceLive)
	assert.Equal(t, 0.000031, *patched.OutputCostPerStandardSpeechAudioTokenVoiceLive)
	assert.Equal(t, 0.00004, *patched.InputCostPerCustomSpeechAudioTokenVoiceLive)
	assert.Equal(t, 0.000055, *patched.OutputCostPerCustomSpeechAudioTokenVoiceLive)
	require.NotNil(t, patched.OutputCostPerAvatarSecond)
	require.NotNil(t, patched.OutputCostPerCustomAvatarSecond)
	assert.Equal(t, 0.50/60, *patched.OutputCostPerAvatarSecond)
	assert.Equal(t, 0.60/60, *patched.OutputCostPerCustomAvatarSecond)
}
