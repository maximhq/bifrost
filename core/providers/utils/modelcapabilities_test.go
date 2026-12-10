package utils

import (
	"slices"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func capsWithMax(v int) *schemas.ModelCapabilities {
	return &schemas.ModelCapabilities{MaxOutputTokens: new(v)}
}

// withResolver installs a capability resolver for the duration of a test.
func withResolver(t *testing.T, fn func(schemas.ModelProvider, string) *schemas.ModelCapabilities) {
	t.Helper()
	SetCapabilityResolver(fn)
	t.Cleanup(func() { SetCapabilityResolver(nil) })
}

// Core holds no capability state of its own: with nothing installed every
// lookup misses so callers fall back to their own detection. That is what keeps
// a catalog-less deployment working.
func TestCapabilitiesFor_NoResolverInstalled(t *testing.T) {
	SetCapabilityResolver(nil)
	if got := CapabilitiesFor(schemas.Anthropic, "claude-opus-4-7"); got != nil {
		t.Errorf("expected nil without a resolver, got %+v", got)
	}
}

func TestCapabilitiesFor_DelegatesProviderAndModel(t *testing.T) {
	type ask struct {
		provider schemas.ModelProvider
		model    string
	}
	var asked []ask
	withResolver(t, func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		asked = append(asked, ask{p, m})
		return capsWithMax(16384)
	})

	got := CapabilitiesFor(schemas.Azure, "gpt-5.1-chat")
	if got == nil || *got.MaxOutputTokens != 16384 {
		t.Fatalf("expected the resolver's record, got %+v", got)
	}
	if len(asked) != 1 || asked[0] != (ask{schemas.Azure, "gpt-5.1-chat"}) {
		t.Errorf("expected one (azure, gpt-5.1-chat) lookup, got %+v", asked)
	}
}

// An empty model short-circuits before the resolver: there is nothing to look up
// and the datasheet has no row for "".
func TestCapabilitiesFor_EmptyModelSkipsResolver(t *testing.T) {
	called := false
	withResolver(t, func(schemas.ModelProvider, string) *schemas.ModelCapabilities {
		called = true
		return capsWithMax(1)
	})

	if got := CapabilitiesFor(schemas.Anthropic, ""); got != nil {
		t.Errorf("expected nil for an empty model, got %+v", got)
	}
	if called {
		t.Error("resolver must not be consulted for an empty model")
	}
}

func TestGetMaxOutputTokensOrDefault(t *testing.T) {
	withResolver(t, func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == schemas.Anthropic && m == "test-or-default" {
			return capsWithMax(16384)
		}
		return nil
	})

	if got := GetMaxOutputTokensOrDefault(schemas.Anthropic, "test-or-default", 4096); got != 16384 {
		t.Errorf("expected the record's ceiling 16384, got %d", got)
	}
	if got := GetMaxOutputTokensOrDefault(schemas.OpenAI, "missing-model-default", 4096); got != 4096 {
		t.Errorf("expected default 4096 for a model with no record, got %d", got)
	}
}

// Claude requires max_tokens on every request, so a model with no record still
// resolves through the static table rather than the caller's generic default.
func TestGetMaxOutputTokensOrDefault_ClaudeStaticFallback(t *testing.T) {
	SetCapabilityResolver(nil)
	if got := GetMaxOutputTokensOrDefault(schemas.Bedrock, "us.anthropic.claude-opus-4-6-v1:0", 4096); got != 128000 {
		t.Errorf("expected static 128000 for claude-opus-4-6, got %d", got)
	}
}

// KnownClaudeMaxOutputTokens is the static ceiling callers fall back to when the
// datasheet has no row; zero means the model has no known limit.
func TestKnownClaudeMaxOutputTokens(t *testing.T) {
	for model, want := range map[string]int{
		"claude-haiku-4-5":                         64000,
		"anthropic.claude-haiku-4-5-20251001-v1:0": 64000,
		"claude-sonnet-4-6":                        128000,
		"claude-opus-5-5":                          128000,
		"global.anthropic.claude-opus-5-5":         128000,
		"eu.anthropic.claude-sonnet-5-5":           128000,
		"eu.anthropic.claude-haiku-5-5":            128000,
		"global.anthropic.claude-fable-5-1":        128000,
		"claude-unknown-9":                         0,
		"gpt-4o":                                   0,
	} {
		if got := KnownClaudeMaxOutputTokens(model); got != want {
			t.Errorf("KnownClaudeMaxOutputTokens(%q) = %d, want %d", model, got, want)
		}
	}
}

func TestIsVertexMultiRegionOnlyModel(t *testing.T) {
	yes := true
	withResolver(t, func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == schemas.Vertex && m == "claude-opus-4-7" {
			return &schemas.ModelCapabilities{IsVertexMultiRegionOnly: &yes}
		}
		return nil
	})

	if !IsVertexMultiRegionOnlyModel("claude-opus-4-7") {
		t.Error("expected the flagged model to report multi-region-only")
	}
	if IsVertexMultiRegionOnlyModel("claude-sonnet-4-5") {
		t.Error("expected an unflagged model to report false")
	}
}

func TestNormalizeClaudeModelName(t *testing.T) {
	tests := []struct {
		input    string
		expected string
		desc     string
	}{
		// Anthropic direct (bare model names)
		{"claude-sonnet-4-5", "claude-sonnet-4-5", "Anthropic: no version suffix"},
		{"claude-sonnet-4-20250514", "claude-sonnet-4", "Anthropic: date suffix"},
		{"claude-opus-4-5", "claude-opus-4-5", "Anthropic: no version suffix"},
		{"claude-opus-4-6-20250514", "claude-opus-4-6", "Anthropic: date suffix"},
		{"claude-sonnet-4-6", "claude-sonnet-4-6", "Anthropic: no version suffix"},
		{"claude-3-5-sonnet-20241022", "claude-3-5-sonnet", "Anthropic: legacy date suffix"},
		{"claude-3-7-sonnet-20250219", "claude-3-7-sonnet", "Anthropic: legacy date suffix"},

		// Bedrock (anthropic. prefix + -v1:0 suffix)
		{"anthropic.claude-3-sonnet-20240229-v1:0", "claude-3-sonnet", "Bedrock: prefix + v1:0"},
		{"anthropic.claude-opus-4-6-v1", "claude-opus-4-6", "Bedrock: prefix + v1 no colon"},
		{"anthropic.claude-3-7-sonnet-v1", "claude-3-7-sonnet", "Bedrock: prefix + v1 no colon"},
		{"anthropic.claude-sonnet-4-20250514-v1:0", "claude-sonnet-4", "Bedrock: prefix + date + v1:0"},
		{"anthropic.claude-3-5-sonnet-20241022-v1:0", "claude-3-5-sonnet", "Bedrock: prefix + legacy date + v1:0"},

		// Bedrock with region prefix
		{"us.anthropic.claude-sonnet-4-6", "claude-sonnet-4-6", "Bedrock regional: us prefix"},
		{"us.anthropic.claude-3-sonnet-20240229-v1:0", "claude-3-sonnet", "Bedrock regional: us + v1:0"},
		{"global.anthropic.claude-opus-4-6-20260301-v1:0", "claude-opus-4-6", "Bedrock regional: global + date + v1:0"},
		{"eu.anthropic.claude-sonnet-4-5-20250929-v1:0", "claude-sonnet-4-5", "Bedrock regional: eu + date + v1:0"},

		// Vertex (same as Anthropic direct — deployment is bare model name)
		{"claude-sonnet-4-5", "claude-sonnet-4-5", "Vertex: bare model"},
		{"claude-sonnet-4-20250514", "claude-sonnet-4", "Vertex: date suffix"},

		// Azure (deployment names — typically bare model names)
		{"claude-opus-4-5", "claude-opus-4-5", "Azure: deployment name"},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			got := normalizeClaudeModelName(tt.input)
			if got != tt.expected {
				t.Errorf("normalizeClaudeModelName(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestGetMaxOutputTokensOrDefaultStaticFallback(t *testing.T) {
	// Use a fresh cache with no entries to test static fallback only
	// We test via the normalizeClaudeModelName + map lookup directly
	// since the global cache may have entries from other tests
	tests := []struct {
		model    string
		expected int
		desc     string
	}{
		// Anthropic direct
		{"claude-sonnet-4-20250514", 64000, "Anthropic: claude-sonnet-4"},
		{"claude-opus-4-6-20250514", 128000, "Anthropic: claude-opus-4-6"},
		{"claude-3-5-sonnet-20241022", 8192, "Anthropic: claude-3-5-sonnet"},

		// Bedrock
		{"anthropic.claude-sonnet-4-20250514-v1:0", 64000, "Bedrock: claude-sonnet-4"},
		{"anthropic.claude-opus-4-6-v1", 128000, "Bedrock: claude-opus-4-6"},
		{"anthropic.claude-3-5-sonnet-20241022-v1:0", 8192, "Bedrock: claude-3-5-sonnet"},

		// Bedrock with region prefix
		{"us.anthropic.claude-opus-4-6-v1:0", 128000, "Bedrock regional: claude-opus-4-6"},
		{"global.anthropic.claude-sonnet-4-5-20250929-v1:0", 64000, "Bedrock regional: claude-sonnet-4-5"},
		{"eu.anthropic.claude-3-haiku-20240307-v1:0", 4096, "Bedrock regional: claude-3-haiku"},

		// Vertex
		{"claude-opus-4-5", 64000, "Vertex: claude-opus-4-5"},
		{"claude-haiku-4-5", 64000, "Vertex: claude-haiku-4-5"},

		// Azure
		{"claude-3-5-sonnet-20241022", 8192, "Azure: claude-3-5-sonnet"},
		{"claude-sonnet-4-6", 128000, "Azure: claude-sonnet-4-6"},

		// Non-Claude models should return the default
		{"gpt-4o", 4096, "Non-Claude: gpt-4o"},
		{"gemini-2.0-flash", 4096, "Non-Claude: gemini-2.0-flash"},
		{"command-r-plus", 4096, "Non-Claude: command-r-plus"},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			// Test the static fallback logic directly
			got := staticAnthropicFallback(tt.model, 4096)
			if got != tt.expected {
				t.Errorf("staticAnthropicFallback(%q, 4096) = %d, want %d", tt.model, got, tt.expected)
			}
		})
	}
}

// staticAnthropicFallback is a test helper that mimics the fallback logic
// in GetMaxOutputTokensOrDefault without going through the global cache.
func staticAnthropicFallback(model string, defaultValue int) int {
	if !contains(model, "claude") {
		return defaultValue
	}
	base := normalizeClaudeModelName(model)
	if m, ok := knownAnthropicMaxOutputTokens[base]; ok {
		return m
	}
	return defaultValue
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(substr) == 0 || indexSubstring(s, substr) >= 0)
}

func indexSubstring(s, substr string) int {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

// TestFitOutputTokens pins how a request sized for one model is fitted to another:
// a cap above the ceiling is lowered and the budget scaled with it, a budget is
// kept inside the model's range and under the cap it runs with, and only values
// the caller sent are touched.
func TestFitOutputTokens(t *testing.T) {
	withResolver(t, func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		switch model {
		case "gemini-2.5-pro":
			return capsWithMax(65536)
		case "gpt-oss-120b":
			return &schemas.ModelCapabilities{MinOutputTokens: new(16)}
		}
		return nil
	})

	tests := []struct {
		name        string
		provider    schemas.ModelProvider
		model       string
		defaultMax  int
		maxTokens   *int
		budget      *int
		wantMax     *int
		wantBudget  *int
		wantChanges []string
	}{
		{name: "cap above Claude ceiling is lowered and budget scaled with it", provider: schemas.Anthropic, model: "claude-haiku-4-5-20251001",
			maxTokens: new(128000), budget: new(100000), wantMax: new(64000), wantBudget: new(50000),
			wantChanges: []string{"max_completion_tokens: 128000 -> 64000", "reasoning.max_tokens: 100000 -> 50000"}},
		{name: "huge cap and budget scale without overflowing", provider: schemas.Anthropic, model: "claude-haiku-4-5-20251001",
			maxTokens: new(1000000000000000), budget: new(500000000000000), wantMax: new(64000), wantBudget: new(32000),
			wantChanges: []string{"max_completion_tokens: 1000000000000000 -> 64000", "reasoning.max_tokens: 500000000000000 -> 32000"}},
		{name: "cap and budget within limits are untouched", provider: schemas.Anthropic, model: "claude-haiku-4-5-20251001",
			maxTokens: new(32000), budget: new(8000), wantMax: new(32000), wantBudget: new(8000)},
		{name: "budget at or above the old cap ends under the lowered cap", provider: schemas.Anthropic, model: "claude-haiku-4-5-20251001",
			maxTokens: new(200000), budget: new(200000), wantMax: new(64000), wantBudget: new(63999),
			wantChanges: []string{"max_completion_tokens: 200000 -> 64000", "reasoning.max_tokens: 200000 -> 63999"}},
		{name: "budget without a cap stays under the model ceiling", provider: schemas.Anthropic, model: "claude-haiku-4-5-20251001",
			budget: new(100000), wantBudget: new(63999), wantChanges: []string{"reasoning.max_tokens: 100000 -> 63999"}},
		{name: "budget below the Claude floor is raised", provider: schemas.Bedrock, model: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			budget: new(512), wantBudget: new(1024), wantChanges: []string{"reasoning.max_tokens: 512 -> 1024"}},
		{name: "caller's own cap/budget pairing is left alone", provider: schemas.Anthropic, model: "claude-haiku-4-5-20251001",
			maxTokens: new(16000), budget: new(32000), wantMax: new(16000), wantBudget: new(32000)},
		{name: "budget above the Gemini range is lowered", provider: schemas.Gemini, model: "gemini-2.5-pro",
			budget: new(64000), wantBudget: new(32768), wantChanges: []string{"reasoning.max_tokens: 64000 -> 32768"}},
		{name: "budget below the Gemini range is raised", provider: schemas.Gemini, model: "gemini-2.5-flash-lite",
			budget: new(100), wantBudget: new(512), wantChanges: []string{"reasoning.max_tokens: 100 -> 512"}},
		{name: "datasheet ceiling lowers the cap and the scaled budget lands in range", provider: schemas.Gemini, model: "gemini-2.5-pro",
			maxTokens: new(1000000), budget: new(100000), wantMax: new(65536), wantBudget: new(6553),
			wantChanges: []string{"max_completion_tokens: 1000000 -> 65536", "reasoning.max_tokens: 100000 -> 6553"}},
		{name: "off and dynamic budgets pass through", provider: schemas.Gemini, model: "gemini-2.5-pro",
			maxTokens: new(1000000), budget: new(-1), wantMax: new(65536), wantBudget: new(-1),
			wantChanges: []string{"max_completion_tokens: 1000000 -> 65536"}},
		{name: "cap below the datasheet floor is raised", provider: schemas.Bedrock, model: "gpt-oss-120b",
			maxTokens: new(1), wantMax: new(16), wantChanges: []string{"max_completion_tokens: 1 -> 16"}},
		{name: "default limit applies when the record has none", provider: schemas.OpenAI, model: "gpt-4o", defaultMax: 16384,
			maxTokens: new(1000000), wantMax: new(16384), wantChanges: []string{"max_completion_tokens: 1000000 -> 16384"}},
		{name: "record limit wins over the default", provider: schemas.Gemini, model: "gemini-2.5-pro", defaultMax: 8192,
			maxTokens: new(1000000), wantMax: new(65536), wantChanges: []string{"max_completion_tokens: 1000000 -> 65536"}},
		{name: "model with no limits is untouched", provider: schemas.OpenAI, model: "mystery-model",
			maxTokens: new(1000000), budget: new(500000), wantMax: new(1000000), wantBudget: new(500000)},
		{name: "absent values stay absent", provider: schemas.Anthropic, model: "claude-haiku-4-5-20251001"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotMax, gotBudget, changes := FitOutputTokens(schemas.ResolveModelCaps(tt.provider, tt.model), tt.defaultMax, "max_completion_tokens", tt.maxTokens, tt.budget)
			if !equalIntPtr(gotMax, tt.wantMax) {
				t.Errorf("max = %v, want %v", derefInt(gotMax), derefInt(tt.wantMax))
			}
			if !equalIntPtr(gotBudget, tt.wantBudget) {
				t.Errorf("budget = %v, want %v", derefInt(gotBudget), derefInt(tt.wantBudget))
			}
			if !slices.Equal(changes, tt.wantChanges) {
				t.Errorf("changes = %v, want %v", changes, tt.wantChanges)
			}
		})
	}
}

// A fitted value is a new pointer; the caller's pointers keep what was sent, since
// a fallback re-reads them for the next model.
func TestFitOutputTokens_LeavesCallerPointers(t *testing.T) {
	maxTokens, budget := new(128000), new(100000)
	FitOutputTokens(schemas.ResolveModelCaps(schemas.Anthropic, "claude-haiku-4-5-20251001"), 0, "max_completion_tokens", maxTokens, budget)
	if *maxTokens != 128000 || *budget != 100000 {
		t.Errorf("caller's values mutated: max=%d budget=%d", *maxTokens, *budget)
	}
}

func equalIntPtr(a, b *int) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func derefInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}
