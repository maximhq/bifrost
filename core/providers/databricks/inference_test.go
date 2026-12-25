package databricks

import (
	"context"
	"reflect"
	"strings"
	"sync"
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
// every model but OpenAI's (by name or alias family), and on either surface a model whose native
// route has already declined.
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
		{name: "declined on the ai gateway", model: "system.ai.gpt-oss-120b", want: true, setup: func(ctx *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key) {
			provider.responsesUnsupported.Store(provider.routeCacheKey(ctx, key, "system.ai.gpt-oss-120b"), struct{}{})
		}},
		{name: "any model on model serving", model: "databricks-claude-sonnet-4-6", want: false},
		{name: "declined on model serving", model: "databricks-gpt-oss-120b", want: true, setup: func(ctx *schemas.BifrostContext, provider *DatabricksProvider, key schemas.Key) {
			provider.responsesUnsupported.Store(provider.routeCacheKey(ctx, key, "databricks-gpt-oss-120b"), struct{}{})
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

// TestRouteCacheKeyScopesDeclines pins that a declined native route stays declined only for the
// resource that declined it. A bare name is a Model Serving endpoint through an alias or a
// model_serving key, and a system.ai model on the AI Gateway otherwise: two resources. The bare
// name and its system.ai form on the AI Gateway are one resource and share the decision.
func TestRouteCacheKeyScopesDeclines(t *testing.T) {
	declined := func(marker string) *schemas.BifrostError {
		return &schemas.BifrostError{StatusCode: new(400), Error: &schemas.ErrorField{Message: marker + " for model x"}}
	}
	routes := []struct {
		field   string // the DatabricksProvider map this route records declines in
		model   string
		memory  func(*DatabricksProvider) *sync.Map
		native  func(ctx *schemas.BifrostContext, p *DatabricksProvider, key schemas.Key, model string) bool
		decline func(ctx *schemas.BifrostContext, p *DatabricksProvider, key schemas.Key, model string)
	}{
		{
			field: "messagesUnsupported", model: "claude-sonnet-4-6",
			memory: func(p *DatabricksProvider) *sync.Map { return &p.messagesUnsupported },
			native: func(ctx *schemas.BifrostContext, p *DatabricksProvider, key schemas.Key, model string) bool {
				return p.useMessagesAPI(ctx, key, model)
			},
			decline: func(ctx *schemas.BifrostContext, p *DatabricksProvider, key schemas.Key, model string) {
				p.messagesDeclined(ctx, key, model, declined(messagesPassthroughUnsupportedMarker))
			},
		},
		{
			field: "geminiUnsupported", model: "gemini-3-8-flash",
			memory: func(p *DatabricksProvider) *sync.Map { return &p.geminiUnsupported },
			native: func(ctx *schemas.BifrostContext, p *DatabricksProvider, key schemas.Key, model string) bool {
				return p.useGeminiAPI(ctx, key, model)
			},
			decline: func(ctx *schemas.BifrostContext, p *DatabricksProvider, key schemas.Key, model string) {
				p.geminiDeclined(ctx, key, model, declined(geminiPassthroughUnsupportedMarker))
			},
		},
		{
			field: "responsesUnsupported", model: "gpt-5-5",
			memory: func(p *DatabricksProvider) *sync.Map { return &p.responsesUnsupported },
			native: func(ctx *schemas.BifrostContext, p *DatabricksProvider, key schemas.Key, model string) bool {
				return !p.emulateResponses(ctx, key, model)
			},
			decline: func(ctx *schemas.BifrostContext, p *DatabricksProvider, key schemas.Key, model string) {
				p.markResponsesUnsupported(ctx, key, model)
			},
		},
	}

	// Every map that records declines needs a row, so a new native route cannot skip this test.
	covered := map[string]bool{}
	for _, route := range routes {
		covered[route.field] = true
	}
	providerType := reflect.TypeFor[DatabricksProvider]()
	for i := range providerType.NumField() {
		field := providerType.Field(i)
		if field.Type == reflect.TypeFor[sync.Map]() && strings.HasSuffix(field.Name, "Unsupported") && !covered[field.Name] {
			t.Errorf("DatabricksProvider.%s records declined routes but has no row in this test", field.Name)
		}
	}

	plain := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	aliased := func(model string) *schemas.BifrostContext {
		ctx := plain()
		ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "fast", Config: &schemas.AliasConfig{ModelID: model}})
		return ctx
	}
	for _, route := range routes {
		t.Run(route.field, func(t *testing.T) {
			t.Run("alias endpoint decline leaves the ai gateway model native", func(t *testing.T) {
				provider, key := newInferenceTestProvider(t)
				route.decline(aliased(route.model), provider, key, route.model)
				if route.native(aliased(route.model), provider, key, route.model) {
					t.Error("the declining Model Serving endpoint is still sent to the native route")
				}
				if !route.native(plain(), provider, key, route.model) {
					t.Errorf("%s on the AI Gateway lost the native route to a Model Serving decline", route.model)
				}
			})
			t.Run("model_serving key decline leaves an ai_gateway key native", func(t *testing.T) {
				provider, key := newInferenceTestProvider(t)
				servingKey := key
				servingKey.DatabricksKeyConfig = &schemas.DatabricksKeyConfig{WorkspaceURL: key.DatabricksKeyConfig.WorkspaceURL, APIFormat: schemas.DatabricksAPIFormatModelServing}
				gatewayKey := key
				gatewayKey.DatabricksKeyConfig = &schemas.DatabricksKeyConfig{WorkspaceURL: key.DatabricksKeyConfig.WorkspaceURL, APIFormat: schemas.DatabricksAPIFormatAIGateway}
				route.decline(plain(), provider, servingKey, route.model)
				if route.native(plain(), provider, servingKey, route.model) {
					t.Error("the declining Model Serving endpoint is still sent to the native route")
				}
				if !route.native(plain(), provider, gatewayKey, route.model) {
					t.Errorf("%s on an ai_gateway key lost the native route to a model_serving key's decline", route.model)
				}
			})
			t.Run("ai gateway decline covers the system.ai name", func(t *testing.T) {
				provider, key := newInferenceTestProvider(t)
				route.decline(plain(), provider, key, route.model)
				if route.native(plain(), provider, key, "system.ai."+route.model) {
					t.Errorf("system.ai.%s is the resource that declined, but still goes native", route.model)
				}
				entries := 0
				route.memory(provider).Range(func(_, _ any) bool { entries++; return true })
				if entries != 1 {
					t.Errorf("%s holds %d entries, want 1", route.field, entries)
				}
			})
		})
	}
}
