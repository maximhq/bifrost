package databricks

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func newInferenceTestProvider(tb testing.TB) (*DatabricksProvider, schemas.Key) {
	tb.Helper()
	provider, err := NewDatabricksProvider(&schemas.ProviderConfig{}, testLogger{})
	if err != nil {
		tb.Fatalf("NewDatabricksProvider: %v", err)
	}
	key := schemas.Key{
		Value:               *schemas.NewSecretVar("dapi-test"),
		DatabricksKeyConfig: &schemas.DatabricksKeyConfig{WorkspaceURL: *schemas.NewSecretVar("adb-1.azuredatabricks.net")},
	}
	return provider, key
}

// TestEmulateResponses pins which Responses requests skip the native route: on the AI Gateway
// every model but OpenAI's (by name or alias family) and anything with a path override, and on
// either surface a model whose native route has already declined.
func TestEmulateResponses(t *testing.T) {
	openAIFamily := schemas.ModelFamilyOpenAI
	tests := []struct {
		name  string
		model string
		setup func(ctx *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key)
		want  bool
	}{
		{name: "gpt on the ai gateway", model: "system.ai.gpt-5-5", want: false},
		{name: "gpt short name on the ai gateway", model: "gpt-6-2-sol", want: false},
		{name: "claude on the ai gateway", model: "system.ai.claude-sonnet-4-6", want: true},
		{name: "custom service with an openai alias family", model: "main.default.router", want: false, setup: func(ctx *schemas.BifrostContext, _ *DatabricksProvider, _ schemas.Key) {
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "router", Config: &schemas.AliasConfig{ModelID: "main.default.router", ModelFamily: &openAIFamily}})
		}},
		{name: "path override on the ai gateway", model: "system.ai.gpt-5-5", want: true, setup: func(ctx *schemas.BifrostContext, _ *DatabricksProvider, _ schemas.Key) {
			ctx.SetValue(schemas.BifrostContextKeyURLPath, "/chat/completions")
		}},
		{name: "declined on the ai gateway", model: "system.ai.gpt-oss-120b", want: true, setup: func(_ *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key) {
			provider.responsesUnsupported.Store(provider.routeCacheKey(key, "system.ai.gpt-oss-120b"), struct{}{})
		}},
		{name: "any model on model serving", model: "databricks-claude-sonnet-4-6", want: false},
		{name: "declined on model serving", model: "databricks-gpt-oss-120b", want: true, setup: func(_ *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key) {
			provider.responsesUnsupported.Store(provider.routeCacheKey(key, "databricks-gpt-oss-120b"), struct{}{})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, key := newInferenceTestProvider(t)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.setup != nil {
				tt.setup(ctx, provider, key)
			}
			if got := provider.emulateResponses(ctx, key, tt.model); got != tt.want {
				t.Errorf("emulateResponses(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

// BenchmarkEmulateResponses is the per-request cost of the Responses route decision on the AI
// Gateway. A non-OpenAI model stops at the name check; an OpenAI model adds the declined-map load.
func BenchmarkEmulateResponses(b *testing.B) {
	provider, key := newInferenceTestProvider(b)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, model := range []string{"system.ai.claude-sonnet-4-6", "system.ai.gpt-5-5"} {
		b.Run(model, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				provider.emulateResponses(ctx, key, model)
			}
		})
	}
}
