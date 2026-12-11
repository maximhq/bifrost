package databricks

import (
	"bytes"
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func newMessagesTestProvider(tb testing.TB) (*DatabricksProvider, schemas.Key) {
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

// TestUseMessagesAPI pins which requests go to the Anthropic Messages API: Claude by model name
// or alias family, and nothing that pins the request to the chat surface or that Databricks has
// already declined for the model.
func TestUseMessagesAPI(t *testing.T) {
	anthropicFamily := schemas.ModelFamilyAnthropic
	tests := []struct {
		name  string
		model string
		setup func(ctx *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key)
		want  bool
	}{
		{name: "claude serving endpoint", model: "databricks-claude-sonnet-4-6", want: true},
		{name: "claude ai gateway name", model: "system.ai.claude-opus-4-6", want: true},
		{name: "claude short name", model: "claude-sonnet-5-5", want: true},
		{name: "gpt", model: "databricks-gpt-5-5", want: false},
		{name: "gemini", model: "system.ai.gemini-3-8-flash", want: false},
		{name: "open model", model: "databricks-meta-llama-3-3-70b-instruct", want: false},
		{name: "custom service with a claude alias family", model: "main.default.router", want: true, setup: func(ctx *schemas.BifrostContext, _ *DatabricksProvider, _ schemas.Key) {
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "router", Config: &schemas.AliasConfig{ModelID: "main.default.router", ModelFamily: &anthropicFamily}})
		}},
		{name: "raw request body", model: "databricks-claude-sonnet-4-6", want: false, setup: func(ctx *schemas.BifrostContext, _ *DatabricksProvider, _ schemas.Key) {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		}},
		{name: "path override", model: "databricks-claude-sonnet-4-6", want: false, setup: func(ctx *schemas.BifrostContext, _ *DatabricksProvider, _ schemas.Key) {
			ctx.SetValue(schemas.BifrostContextKeyURLPath, "/chat/completions")
		}},
		{name: "large payload passthrough", model: "databricks-claude-sonnet-4-6", want: false, setup: func(ctx *schemas.BifrostContext, _ *DatabricksProvider, _ schemas.Key) {
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, bytes.NewReader([]byte("{}")))
		}},
		{name: "declined for this model", model: "databricks-claude-sonnet-4-6", want: false, setup: func(_ *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key) {
			provider.messagesUnsupported.Store(provider.routeCacheKey(key, "databricks-claude-sonnet-4-6"), struct{}{})
		}},
		{name: "declined for another model", model: "databricks-claude-sonnet-4-6", want: true, setup: func(_ *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key) {
			provider.messagesUnsupported.Store(provider.routeCacheKey(key, "databricks-claude-opus-4-6"), struct{}{})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, key := newMessagesTestProvider(t)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.setup != nil {
				tt.setup(ctx, provider, key)
			}
			if got := provider.useMessagesAPI(ctx, key, tt.model); got != tt.want {
				t.Errorf("useMessagesAPI(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

// BenchmarkUseMessagesAPI is the per-request cost of the route decision. Non-Claude models stop
// at the family check; Claude adds one map load keyed by workspace host and model.
func BenchmarkUseMessagesAPI(b *testing.B) {
	provider, key := newMessagesTestProvider(b)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, model := range []string{"databricks-gpt-5-5", "databricks-claude-sonnet-4-6"} {
		b.Run(model, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				provider.useMessagesAPI(ctx, key, model)
			}
		})
	}
}
