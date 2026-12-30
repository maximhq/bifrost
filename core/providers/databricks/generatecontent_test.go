package databricks

import (
	"bytes"
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func newGeminiTestProvider(tb testing.TB) (*DatabricksProvider, schemas.Key) {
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

// TestUseGeminiAPI pins which requests go to the Gemini API: Gemini by model name or alias
// family, except large-payload passthrough and models Databricks has already declined.
func TestUseGeminiAPI(t *testing.T) {
	geminiFamily := schemas.ModelFamilyGemini
	tests := []struct {
		name  string
		model string
		setup func(ctx *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key)
		want  bool
	}{
		{name: "gemini serving endpoint", model: "databricks-gemini-3-8-flash", want: true},
		{name: "gemini ai gateway name", model: "system.ai.gemini-4-neon", want: true},
		{name: "gemini short name", model: "gemini-3-8-flash", want: true},
		{name: "custom model service named for gemini", model: "eng.default.databricks-gemini-3-8-flash", want: true},
		{name: "claude", model: "databricks-claude-sonnet-4-6", want: false},
		{name: "gpt", model: "system.ai.gpt-5-5", want: false},
		{name: "embedding", model: "databricks-gte-large-en", want: false},
		{name: "custom service with a gemini alias family", model: "main.default.router", want: true, setup: func(ctx *schemas.BifrostContext, _ *DatabricksProvider, _ schemas.Key) {
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "router", Config: &schemas.AliasConfig{ModelID: "main.default.router", ModelFamily: &geminiFamily}})
		}},
		{name: "large payload passthrough", model: "databricks-gemini-3-8-flash", want: false, setup: func(ctx *schemas.BifrostContext, _ *DatabricksProvider, _ schemas.Key) {
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, bytes.NewReader([]byte("{}")))
		}},
		{name: "declined for this model", model: "databricks-gemini-3-8-flash", want: false, setup: func(ctx *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key) {
			provider.geminiUnsupported.Store(provider.routeCacheKey(ctx, key, "databricks-gemini-3-8-flash"), struct{}{})
		}},
		{name: "declined for another model", model: "databricks-gemini-3-8-flash", want: true, setup: func(ctx *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key) {
			provider.geminiUnsupported.Store(provider.routeCacheKey(ctx, key, "databricks-gemini-3-5-flash"), struct{}{})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, key := newGeminiTestProvider(t)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.setup != nil {
				tt.setup(ctx, provider, key)
			}
			if got := provider.useGeminiAPI(ctx, key, tt.model); got != tt.want {
				t.Errorf("useGeminiAPI(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

// BenchmarkUseGeminiAPI is the per-request cost of the route decision. Non-Gemini models stop at
// the family check; Gemini adds one map load keyed by the resource (routeCacheKey).
func BenchmarkUseGeminiAPI(b *testing.B) {
	provider, key := newGeminiTestProvider(b)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, model := range []string{"databricks-gpt-5-5", "databricks-gemini-3-8-flash"} {
		b.Run(model, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				provider.useGeminiAPI(ctx, key, model)
			}
		})
	}
}

// BenchmarkGeminiChatBody is the per-request cost of building the Gemini body. Without
// passthrough the extra params stay out of the body; with it they are merged in top-level.
func BenchmarkGeminiChatBody(b *testing.B) {
	request := &schemas.BifrostChatRequest{
		Provider: schemas.Databricks,
		Model:    "system.ai.gemini-3-8-flash",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: new(64),
			ExtraParams:         map[string]any{"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}},
		},
	}
	for _, passthrough := range []bool{false, true} {
		name := "passthrough off"
		if passthrough {
			name = "passthrough on"
		}
		b.Run(name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if passthrough {
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, bErr := geminiChatBody(ctx, request); bErr != nil {
					b.Fatal(bErr.Error.Message)
				}
			}
		})
	}
}
