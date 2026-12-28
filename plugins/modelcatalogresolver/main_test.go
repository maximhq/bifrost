package modelcatalogresolver

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog"
)

// testCatalog serves "shared-model" from anthropic, azure and openai, and "solo-model" from openai
// alone, as the live cache holds them once each provider's list-models response has landed.
func testCatalog(t testing.TB) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog := catalogForTest(t, nil)
	catalog.UpsertLive(schemas.OpenAI, "openai-key", false, []string{"shared-model", "solo-model"})
	catalog.UpsertLive(schemas.Azure, "azure-key", false, []string{"shared-model"})
	catalog.UpsertLive(schemas.Anthropic, "anthropic-key", false, []string{"shared-model"})
	return catalog
}

func newTestContext() *schemas.BifrostContext {
	return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
}

// catalogLogs returns the messages the resolver wrote to the request's routing trail.
func catalogLogs(ctx *schemas.BifrostContext) []string {
	var out []string
	for _, entry := range ctx.GetRoutingEngineLogs() {
		if entry.Engine == schemas.RoutingEngineModelCatalog {
			out = append(out, entry.Message)
		}
	}
	return out
}

func requireLog(t *testing.T, ctx *schemas.BifrostContext, want string) {
	t.Helper()
	for _, message := range catalogLogs(ctx) {
		if strings.Contains(message, want) {
			return
		}
	}
	t.Fatalf("no model-catalog trail entry contains %q: %v", want, catalogLogs(ctx))
}

func TestInitRequiresACatalog(t *testing.T) {
	if _, err := Init(nil, nil, nil); err == nil {
		t.Fatal("Init accepted a nil catalog")
	}
}

// TestResolveProviderFromCatalog pins how a provider is picked for a model named without one. The
// candidates are sorted so that, with nothing else to go on, the pick is the same on every process.
// The drop-in route the request came in on prefers its own provider when that provider is a
// candidate, an Azure OpenAI SDK on the openai route prefers azure, and an allowlist an earlier
// plugin set narrows the candidates before any of that.
func TestResolveProviderFromCatalog(t *testing.T) {
	everyCandidate := []schemas.ModelProvider{schemas.Anthropic, schemas.Azure, schemas.OpenAI}
	for _, tc := range []struct {
		name           string
		model          string
		integration    string
		azureSDK       bool
		allowed        []schemas.ModelProvider
		wantSelected   schemas.ModelProvider
		wantCandidates []schemas.ModelProvider
		wantLog        string
	}{
		{
			name:    "a model no provider serves resolves to nothing",
			model:   "unknown-model",
			wantLog: "Model catalog has no provider serving model unknown-model",
		},
		{
			name:           "with nothing to go on the alphabetically first candidate is picked",
			model:          "shared-model",
			wantSelected:   schemas.Anthropic,
			wantCandidates: everyCandidate,
		},
		{
			name:           "the openai route prefers openai",
			model:          "shared-model",
			integration:    "openai",
			wantSelected:   schemas.OpenAI,
			wantCandidates: everyCandidate,
		},
		{
			name:           "the azure route prefers azure",
			model:          "shared-model",
			integration:    "azure",
			wantSelected:   schemas.Azure,
			wantCandidates: everyCandidate,
		},
		{
			name:           "an Azure OpenAI SDK on the openai route prefers azure",
			model:          "shared-model",
			integration:    "openai",
			azureSDK:       true,
			wantSelected:   schemas.Azure,
			wantCandidates: everyCandidate,
		},
		{
			name:           "an Azure OpenAI SDK falls back to openai when azure does not serve the model",
			model:          "solo-model",
			integration:    "openai",
			azureSDK:       true,
			wantSelected:   schemas.OpenAI,
			wantCandidates: []schemas.ModelProvider{schemas.OpenAI},
		},
		{
			name:           "a route whose provider is not a candidate keeps the first candidate",
			model:          "shared-model",
			integration:    "genai",
			wantSelected:   schemas.Anthropic,
			wantCandidates: everyCandidate,
		},
		{
			name:           "the allowlist narrows the candidates before the pick",
			model:          "shared-model",
			allowed:        []schemas.ModelProvider{schemas.OpenAI, schemas.Azure},
			wantSelected:   schemas.Azure,
			wantCandidates: []schemas.ModelProvider{schemas.Azure, schemas.OpenAI},
			wantLog:        "provider allowlist is [openai, azure], so excluded 1; remaining providers are [azure, openai]",
		},
		{
			name:           "the allowlist outranks the route's preference",
			model:          "shared-model",
			integration:    "anthropic",
			allowed:        []schemas.ModelProvider{schemas.OpenAI},
			wantSelected:   schemas.OpenAI,
			wantCandidates: []schemas.ModelProvider{schemas.OpenAI},
		},
		{
			name:    "an allowlist that excludes every candidate resolves to nothing",
			model:   "shared-model",
			allowed: []schemas.ModelProvider{schemas.Gemini},
			wantLog: "provider allowlist [gemini] excluded all of them",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newTestContext()
			if tc.integration != "" {
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, tc.integration)
			}
			if tc.azureSDK {
				ctx.SetValue(schemas.BifrostContextKeyIsAzureUserAgent, true)
			}
			if tc.allowed != nil {
				ctx.SetValue(schemas.BifrostContextKeyRoutingAllowedProviders, tc.allowed)
			}
			selected, candidates := ResolveProviderFromCatalog(ctx, testCatalog(t), tc.model)
			if selected != tc.wantSelected {
				t.Fatalf("selected %q, want %q", selected, tc.wantSelected)
			}
			if !slices.Equal(candidates, tc.wantCandidates) {
				t.Fatalf("candidates %v, want %v", candidates, tc.wantCandidates)
			}
			if tc.wantLog != "" {
				requireLog(t, ctx, tc.wantLog)
			}
		})
	}

	t.Run("the realtime paths resolve without a request context", func(t *testing.T) {
		selected, candidates := ResolveProviderFromCatalog(nil, testCatalog(t), "shared-model")
		if selected != schemas.Anthropic || !slices.Equal(candidates, everyCandidate) {
			t.Fatalf("got %q from %v, want anthropic from %v", selected, candidates, everyCandidate)
		}
	})
}

// TestPreRequestHook pins what the resolver does to a request. A model named without a provider is
// given the picked provider, and when the caller set no fallbacks of their own, every other candidate
// becomes a fallback for the same model. A provider the caller named, a passthrough request and the
// caller's own fallbacks are never touched.
func TestPreRequestHook(t *testing.T) {
	chat := func(provider schemas.ModelProvider, model string, fallbacks []schemas.Fallback) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionRequest,
			ChatRequest: &schemas.BifrostChatRequest{Provider: provider, Model: model, Fallbacks: fallbacks},
		}
	}
	callerFallbacks := []schemas.Fallback{{Provider: schemas.Gemini, Model: "gemini-2.5-flash"}}
	for _, tc := range []struct {
		name          string
		req           *schemas.BifrostRequest
		allowed       []schemas.ModelProvider
		untouched     bool
		wantProvider  schemas.ModelProvider
		wantFallbacks []schemas.Fallback
		wantLogs      []string
	}{
		{
			// Marked Inferred: core does not let a chain nobody asked for answer a request the
			// primary refused as malformed.
			name:         "a bare model gets the picked provider and every other candidate as an inferred fallback",
			req:          chat("", "shared-model", nil),
			wantProvider: schemas.Anthropic,
			wantFallbacks: []schemas.Fallback{
				{Provider: schemas.Azure, Model: "shared-model", Inferred: true},
				{Provider: schemas.OpenAI, Model: "shared-model", Inferred: true},
			},
			wantLogs: []string{
				"No provider specified for model shared-model, found 3 options in model catalog: [anthropic, azure, openai], selected: anthropic",
				"Added 2 catalog fallback provider(s) for model shared-model: [azure, openai]",
			},
		},
		{
			name:          "the caller's own fallbacks are kept",
			req:           chat("", "shared-model", callerFallbacks),
			wantProvider:  schemas.Anthropic,
			wantFallbacks: callerFallbacks,
		},
		{
			name:         "a model only one provider serves gets no fallbacks",
			req:          chat("", "solo-model", nil),
			wantProvider: schemas.OpenAI,
		},
		{
			name:          "the allowlist decides the fallbacks as well as the pick",
			req:           chat("", "shared-model", nil),
			allowed:       []schemas.ModelProvider{schemas.OpenAI, schemas.Azure},
			wantProvider:  schemas.Azure,
			wantFallbacks: []schemas.Fallback{{Provider: schemas.OpenAI, Model: "shared-model", Inferred: true}},
		},
		{
			name: "an embedding request is resolved the same way",
			req: &schemas.BifrostRequest{
				RequestType:      schemas.EmbeddingRequest,
				EmbeddingRequest: &schemas.BifrostEmbeddingRequest{Model: "solo-model"},
			},
			wantProvider: schemas.OpenAI,
		},
		{
			name:     "a model no provider serves leaves the provider empty and says the request will fail",
			req:      chat("", "unknown-model", nil),
			wantLogs: []string{"No provider could be resolved for model unknown-model; request will fail provider validation"},
		},
		{
			name:         "a provider the caller named is left alone",
			req:          chat(schemas.OpenAI, "shared-model", nil),
			untouched:    true,
			wantProvider: schemas.OpenAI,
		},
		{
			name: "a passthrough request is left alone",
			req: &schemas.BifrostRequest{
				RequestType:        schemas.PassthroughRequest,
				PassthroughRequest: &schemas.BifrostPassthroughRequest{Model: "shared-model"},
			},
			untouched: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin, err := Init(testCatalog(t), nil, nil)
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			ctx := newTestContext()
			if tc.allowed != nil {
				ctx.SetValue(schemas.BifrostContextKeyRoutingAllowedProviders, tc.allowed)
			}
			if err := plugin.PreRequestHook(ctx, tc.req); err != nil {
				t.Fatalf("PreRequestHook: %v", err)
			}
			provider, _, fallbacks := tc.req.GetRequestFields()
			if provider != tc.wantProvider {
				t.Fatalf("provider %q, want %q", provider, tc.wantProvider)
			}
			if !slices.Equal(fallbacks, tc.wantFallbacks) {
				t.Fatalf("fallbacks %v, want %v", fallbacks, tc.wantFallbacks)
			}
			for _, want := range tc.wantLogs {
				requireLog(t, ctx, want)
			}
			engines, _ := ctx.Value(schemas.BifrostContextKeyRoutingEnginesUsed).([]string)
			resolved := !tc.untouched && tc.wantProvider != ""
			if got := slices.Contains(engines, schemas.RoutingEngineModelCatalog); got != resolved {
				t.Fatalf("model-catalog recorded as a routing engine used: %v, want %v (%v)", got, resolved, engines)
			}
			if tc.untouched && len(catalogLogs(ctx)) > 0 {
				t.Fatalf("a request the resolver should not touch has trail entries: %v", catalogLogs(ctx))
			}
		})
	}
}

// TestPreRequestHookDecisionWithSeveralProviders pins that a decision model named without a provider
// is not sent to the alphabetically first of several providers serving it: the provider stays unset
// and the reason core returns names every candidate. One candidate, or an integration route whose
// own provider is a candidate, resolves as for any other request; a chat request with the same
// candidates keeps the alphabetical pick (TestPreRequestHook). A custom provider whose
// allowed_requests forbid decisions, or a built-in provider with no decisions endpoint, cannot
// serve the request, so it is not a candidate unless decision emulation answers it through
// Responses, which the provider must then allow.
func TestPreRequestHookDecisionWithSeveralProviders(t *testing.T) {
	for _, tc := range []struct {
		name         string
		model        string
		integration  string
		alsoServedBy schemas.ModelProvider // also serves shared-model, beyond testCatalog
		// custom are custom providers that also serve shared-model, each with whether its
		// allowed_requests permit decisions.
		custom map[schemas.ModelProvider]bool
		// responses are custom providers whose allowed_requests also permit responses.
		responses []schemas.ModelProvider
		// emulated sets the compat decision-emulation flag (convert_decision_to_responses).
		emulated     bool
		allowed      []schemas.ModelProvider
		wantProvider schemas.ModelProvider
		wantReason   string
	}{
		{
			name:       "two candidates after the allowlist are refused with both named",
			model:      "shared-model",
			allowed:    []schemas.ModelProvider{schemas.OpenAI, schemas.Azure},
			wantReason: "decision model shared-model is served by more than one provider (azure, openai); send it as provider/model, for example azure/shared-model, or add a router that sets the provider",
		},
		{
			name:         "an allowlist that leaves one candidate resolves to it",
			model:        "shared-model",
			allowed:      []schemas.ModelProvider{schemas.Azure},
			wantProvider: schemas.Azure,
		},
		{
			name:         "a model one provider serves resolves to it",
			model:        "solo-model",
			wantProvider: schemas.OpenAI,
		},
		{
			name:         "the openai route still resolves to openai",
			model:        "shared-model",
			integration:  "openai",
			wantProvider: schemas.OpenAI,
		},
		{
			name:         "the typesafe route resolves to typesafe",
			model:        "shared-model",
			integration:  "typesafe",
			alsoServedBy: schemas.Typesafe,
			wantProvider: schemas.Typesafe,
		},
		{
			name:         "a custom provider gated off decisions is not a second candidate",
			model:        "shared-model",
			custom:       map[schemas.ModelProvider]bool{"aaa_gated": false},
			allowed:      []schemas.ModelProvider{schemas.Azure, "aaa_gated"},
			wantProvider: schemas.Azure,
		},
		{
			name:       "a gated custom provider is left out of the named candidates",
			model:      "shared-model",
			custom:     map[schemas.ModelProvider]bool{"aaa_gated": false, "openai_custom": true},
			wantReason: "decision model shared-model is served by more than one provider (azure, openai, openai_custom); send it as provider/model, for example azure/shared-model, or add a router that sets the provider",
		},
		{
			name:         "a responses-only custom provider is not a candidate without decision emulation",
			model:        "shared-model",
			custom:       map[schemas.ModelProvider]bool{"aaa_gated": false},
			responses:    []schemas.ModelProvider{"aaa_gated"},
			allowed:      []schemas.ModelProvider{schemas.Azure, "aaa_gated"},
			wantProvider: schemas.Azure,
		},
		{
			name:       "under decision emulation a responses-only custom provider stays a candidate",
			model:      "shared-model",
			custom:     map[schemas.ModelProvider]bool{"aaa_gated": false},
			responses:  []schemas.ModelProvider{"aaa_gated"},
			emulated:   true,
			allowed:    []schemas.ModelProvider{schemas.Azure, "aaa_gated"},
			wantReason: "decision model shared-model is served by more than one provider (aaa_gated, azure); send it as provider/model, for example aaa_gated/shared-model, or add a router that sets the provider",
		},
		{
			name:         "under decision emulation a responses-only custom provider is no candidate for a model compat treats as native",
			model:        "typesafe/jev-shared",
			alsoServedBy: schemas.OpenRouter,
			custom:       map[schemas.ModelProvider]bool{"aaa_gated": false},
			responses:    []schemas.ModelProvider{"aaa_gated"},
			emulated:     true,
			wantProvider: schemas.OpenRouter,
		},
		{
			name:         "decision emulation does not revive a provider that allows neither decisions nor responses",
			model:        "shared-model",
			custom:       map[schemas.ModelProvider]bool{"aaa_gated": false},
			emulated:     true,
			allowed:      []schemas.ModelProvider{schemas.Azure, "aaa_gated"},
			wantProvider: schemas.Azure,
		},
		{
			name:         "under decision emulation a built-in provider whose Responses is unsupported is no candidate",
			model:        "shared-model",
			alsoServedBy: schemas.Soniox,
			emulated:     true,
			allowed:      []schemas.ModelProvider{schemas.Azure, schemas.Soniox},
			wantProvider: schemas.Azure,
		},
		{
			name:       "every candidate gated off decisions recommends none",
			model:      "shared-model",
			custom:     map[schemas.ModelProvider]bool{"aaa_gated": false, "bbb_gated": false},
			allowed:    []schemas.ModelProvider{"aaa_gated", "bbb_gated"},
			wantReason: "decision model shared-model is served only by providers that cannot serve decisions (aaa_gated, bbb_gated): they do not support this model for decisions or their allowed_requests block a required operation; send provider/model for a provider that can serve this decision",
		},
		{
			name:         "a built-in provider with no decisions endpoint is not a second candidate",
			model:        "shared-model",
			allowed:      []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic},
			wantProvider: schemas.OpenAI,
		},
		{
			name:       "under decision emulation a built-in provider with no decisions endpoint stays a candidate",
			model:      "shared-model",
			emulated:   true,
			allowed:    []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic},
			wantReason: "decision model shared-model is served by more than one provider (anthropic, openai); send it as provider/model, for example anthropic/shared-model, or add a router that sets the provider",
		},
		{
			name:         "under decision emulation a custom provider that allows decisions but not responses is no candidate for a model compat emulates",
			model:        "shared-model",
			custom:       map[schemas.ModelProvider]bool{"aaa_decisions": true},
			emulated:     true,
			allowed:      []schemas.ModelProvider{schemas.Azure, "aaa_decisions"},
			wantProvider: schemas.Azure,
		},
		{
			name:       "candidates with no decisions endpoint and gated off decisions recommend none",
			model:      "shared-model",
			custom:     map[schemas.ModelProvider]bool{"aaa_gated": false},
			allowed:    []schemas.ModelProvider{schemas.Anthropic, "aaa_gated"},
			wantReason: "decision model shared-model is served only by providers that cannot serve decisions (aaa_gated, anthropic): they do not support this model for decisions or their allowed_requests block a required operation; send provider/model for a provider that can serve this decision",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := testCatalog(t)
			// The OpenAI integration harness serves its shared name as a decision model alias.
			catalog.SetKeyConfigForProvider(schemas.OpenAI, []schemas.Key{{ID: "openai-key", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{
				"shared-model": {ModelID: "gpt-6-luna"},
			}}})
			if tc.alsoServedBy != "" {
				catalog.UpsertLive(tc.alsoServedBy, string(tc.alsoServedBy)+"-key", false, []string{tc.model})
			}
			var live *livestore.Store
			if tc.custom != nil {
				live = customProvidersForTest(t, tc.custom, tc.responses...)
				for prov := range tc.custom {
					catalog.UpsertLive(prov, string(prov)+"-key", false, []string{tc.model})
				}
			}
			plugin, err := Init(catalog, live, nil)
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			ctx := newTestContext()
			if tc.allowed != nil {
				ctx.SetValue(schemas.BifrostContextKeyRoutingAllowedProviders, tc.allowed)
			}
			if tc.integration != "" {
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, tc.integration)
			}
			if tc.emulated {
				ctx.SetValue(schemas.BifrostContextKeyCompatConvertDecisionToResponses, true)
			}
			req := &schemas.BifrostRequest{
				RequestType:     schemas.DecisionRequest,
				DecisionRequest: &schemas.BifrostDecisionRequest{Model: tc.model},
			}
			if err := plugin.PreRequestHook(ctx, req); err != nil {
				t.Fatalf("PreRequestHook: %v", err)
			}
			provider, _, fallbacks := req.GetRequestFields()
			if provider != tc.wantProvider {
				t.Fatalf("provider %q, want %q", provider, tc.wantProvider)
			}
			reason := req.ProviderResolutionError
			if reason != tc.wantReason {
				t.Fatalf("resolution error %q, want %q", reason, tc.wantReason)
			}
			if tc.wantReason != "" && len(fallbacks) != 0 {
				t.Fatalf("an unresolved decision request got fallbacks %v", fallbacks)
			}
			for _, fb := range fallbacks {
				if allowsDecisions, custom := tc.custom[fb.Provider]; custom && !allowsDecisions && !tc.emulated {
					t.Fatalf("fallback %q is gated off decisions: %v", fb.Provider, fallbacks)
				}
			}
		})
	}
}

// TestDecisionCandidateAliases pins which keys decide whether a provider accepts a decision model:
// one enabled key that may serve the requested name and resolves it, through its own aliases, to a
// decision model is enough, and keys the request cannot use do not count.
func TestDecisionCandidateAliases(t *testing.T) {
	const luna, chat = "gpt-6-luna", "gpt-4o"
	all := schemas.WhiteList{"*"}
	alias := func(name, target string) schemas.KeyAliases {
		return schemas.KeyAliases{name: {ModelID: target}}
	}
	named := schemas.KeyAliases{
		"deployment": {ModelID: "opaque", ModelName: schemas.Ptr(luna)},
		"chat":       {ModelID: luna, ModelName: schemas.Ptr(chat)},
	}
	split := []schemas.Key{
		{ID: "a", Name: "key-a", Models: all, Aliases: alias("shared", luna)},
		{ID: "b", Name: "key-b", Models: all, Aliases: alias("shared", chat)},
	}
	for _, tc := range []struct {
		name     string
		model    string // "shared" when empty
		keys     []schemas.Key
		ctx      map[schemas.BifrostContextKey]any
		vkKeys   schemas.WhiteList // key_ids of the request's virtual key; nil sends none
		eligible bool
	}{
		{name: "alias to a decision model", keys: split[:1], eligible: true},
		{name: "alias whose model name is a decision model", model: "deployment", keys: []schemas.Key{{ID: "a", Models: all, Aliases: named}}, eligible: true},
		{name: "alias whose model name is a chat model", model: "chat", keys: []schemas.Key{{ID: "a", Models: all, Aliases: named}}},
		{name: "last key cannot serve the alias it maps to a chat model", eligible: true, keys: []schemas.Key{
			{ID: "a", Models: schemas.WhiteList{"shared"}, Aliases: alias("shared", luna)},
			{ID: "b", Models: schemas.WhiteList{"other"}, Aliases: alias("shared", chat)},
		}},
		{name: "last of two usable keys maps to a chat model", keys: split, eligible: true},
		{name: "first of two usable keys maps to a chat model", keys: []schemas.Key{split[1], split[0]}, eligible: true},
		{name: "a key without the alias serves the name itself", model: luna, eligible: true, keys: []schemas.Key{
			{ID: "a", Models: all},
			{ID: "b", Models: all, Aliases: alias(luna, chat)},
		}},
		{name: "every usable key maps to a chat model", keys: []schemas.Key{
			{ID: "a", Models: all, Aliases: alias("shared", chat)},
			{ID: "b", Models: all, Aliases: alias("shared", "gpt-4o-mini")},
		}},
		{name: "the only decision key blacklists the name", keys: []schemas.Key{
			{ID: "a", Models: all, Aliases: alias("shared", chat)},
			{ID: "b", Models: all, BlacklistedModels: schemas.BlackList{"shared"}, Aliases: alias("shared", luna)},
		}},
		{name: "the only decision key is disabled", keys: []schemas.Key{
			{ID: "a", Models: all, Aliases: alias("shared", chat)},
			{ID: "b", Enabled: schemas.Ptr(false), Models: all, Aliases: alias("shared", luna)},
		}},
		{name: "regex alias behind an exact chat alias", model: "team-luna", eligible: true, keys: []schemas.Key{
			{ID: "a", Models: all, Aliases: alias("regex:team-(.*)", "gpt-6-$1")},
			{ID: "b", Models: all, Aliases: alias("team-luna", chat)},
		}},
		{name: "case-insensitive alias", model: "SHARED", keys: split, eligible: true},
		{name: "provider without key data", model: luna, eligible: true},
		{name: "provider without key data, chat model", model: chat},

		{name: "pinned by ID to the chat key", keys: split, ctx: map[schemas.BifrostContextKey]any{schemas.BifrostContextKeyAPIKeyID: "b"}},
		{name: "pinned by ID to the decision key", keys: split, ctx: map[schemas.BifrostContextKey]any{schemas.BifrostContextKeyAPIKeyID: "a"}, eligible: true},
		{name: "pinned by name to the chat key", keys: split, ctx: map[schemas.BifrostContextKey]any{schemas.BifrostContextKeyAPIKeyName: "key-b"}},
		{name: "a router's pin outranks the caller's", keys: split, ctx: map[schemas.BifrostContextKey]any{
			schemas.BifrostContextKeyRoutingPinnedAPIKeyID: "b", schemas.BifrostContextKeyAPIKeyID: "a",
		}},
		{name: "a pin to another provider's key", keys: split, ctx: map[schemas.BifrostContextKey]any{schemas.BifrostContextKeyAPIKeyID: "elsewhere"}, eligible: true},
		{name: "a direct key resolves no alias", keys: split, ctx: map[schemas.BifrostContextKey]any{schemas.BifrostContextKeyDirectKey: schemas.Key{ID: "direct"}}},
		{name: "virtual key allows only the chat key", keys: split, vkKeys: schemas.WhiteList{"b"}},
		{name: "virtual key allows the decision key", keys: split, vkKeys: schemas.WhiteList{"a"}, eligible: true},
		{name: "virtual key allows no key", keys: split, vkKeys: schemas.WhiteList{}},
		{name: "virtual key allows every key", keys: split, vkKeys: all, eligible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := catalogForTest(t, nil)
			if tc.keys != nil {
				catalog.ReplaceKeyConfig(map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: tc.keys})
			}
			plugin, err := Init(catalog, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx := newTestContext()
			for key, value := range tc.ctx {
				ctx.SetValue(key, value)
			}
			if tc.vkKeys != nil {
				permit := grant.NewPermit(grant.PermitVirtualKey, "vk", "vk", true, false, grant.WithProviderPermits([]schemas.ProviderPermit{
					{Provider: string(schemas.OpenAI), AllowedModels: all, KeyIDs: tc.vkKeys},
				}))
				g := grant.New()
				g.SetAccess(grant.NewAccess([]schemas.Permit{permit}, "", nil, "", nil))
				ctx.SetGrant(g)
			}
			model := tc.model
			if model == "" {
				model = "shared"
			}
			got := plugin.allowedForDecision(ctx, []schemas.ModelProvider{schemas.OpenAI}, model)
			if slices.Contains(got, schemas.OpenAI) != tc.eligible {
				t.Errorf("model %s: got candidates %v, want OpenAI eligible: %t", model, got, tc.eligible)
			}
		})
	}
}

// TestDecisionCandidateGates pins, through the hook, which providers stay candidates for a bare
// decision model: an eligible one makes the name ambiguous, an ineligible one leaves the alternative.
func TestDecisionCandidateGates(t *testing.T) {
	for _, tc := range []struct {
		name        string
		provider    schemas.ModelProvider
		model       string
		customBase  schemas.ModelProvider
		operations  *schemas.AllowedRequests
		emulate     bool
		integration string
		keys        []schemas.Key // the provider's keys; nil lists the model from live discovery alone
		eligible    bool
	}{
		{name: "OpenAI chat model", provider: schemas.OpenAI, model: "gpt-4o"},
		{name: "custom OpenAI unrestricted", provider: "custom", customBase: schemas.OpenAI, model: "gpt-4o", eligible: true},
		{name: "OpenAI route cannot force a chat model", provider: schemas.OpenAI, model: "gpt-4o", integration: "openai"},
		{name: "OpenAI native", provider: schemas.OpenAI, model: "gpt-6-luna", eligible: true},
		{name: "Gemini chat model", provider: schemas.Gemini, model: "gemini-3-flash"},
		{name: "Gemini native", provider: schemas.Gemini, model: "gemini-decision-1", eligible: true},
		{name: "custom Gemini chat model", provider: "custom", customBase: schemas.Gemini, model: "gemini-3-flash"},
		{name: "Databricks chat model", provider: schemas.Databricks, model: "databricks-claude-sonnet-4"},
		{name: "Databricks native", provider: schemas.Databricks, model: "ai_decide", eligible: true},
		{name: "Hugging Face needs chat", provider: "custom", customBase: schemas.HuggingFace, model: "llama", emulate: true, operations: &schemas.AllowedRequests{Responses: true}},
		{name: "Hugging Face with both operations", provider: "custom", customBase: schemas.HuggingFace, model: "llama", emulate: true, operations: &schemas.AllowedRequests{Responses: true, ChatCompletion: true}, eligible: true},
		{name: "OpenAI chat fallback", provider: "custom", customBase: schemas.OpenAI, model: "llama", emulate: true, operations: &schemas.AllowedRequests{ChatCompletion: true}, eligible: true},
		{name: "one of two OpenAI keys maps the alias to a decision model", provider: schemas.OpenAI, model: "shared", eligible: true, keys: []schemas.Key{
			{ID: "a", Models: schemas.WhiteList{"shared"}, Aliases: schemas.KeyAliases{"shared": {ModelID: "gpt-6-luna"}}},
			{ID: "b", Models: schemas.WhiteList{"shared"}, Aliases: schemas.KeyAliases{"shared": {ModelID: "gpt-4o"}}},
		}},
		{name: "every OpenAI key maps the alias to a chat model", provider: schemas.OpenAI, model: "shared", keys: []schemas.Key{
			{ID: "a", Models: schemas.WhiteList{"shared"}, Aliases: schemas.KeyAliases{"shared": {ModelID: "gpt-4o-mini"}}},
			{ID: "b", Models: schemas.WhiteList{"shared"}, Aliases: schemas.KeyAliases{"shared": {ModelID: "gpt-4o"}}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := catalogForTest(t, nil)
			if tc.keys != nil {
				catalog.SetKeyConfigForProvider(tc.provider, tc.keys)
			}
			catalog.UpsertLive(tc.provider, "candidate-key", false, []string{tc.model})
			catalog.UpsertLive("alternative", "alternative-key", false, []string{tc.model})
			configs := map[schemas.ModelProvider]*schemas.CustomProviderConfig{"alternative": {BaseProviderType: schemas.OpenAI}}
			if tc.customBase != "" {
				configs[tc.provider] = &schemas.CustomProviderConfig{BaseProviderType: tc.customBase, AllowedRequests: tc.operations}
			}
			plugin, err := Init(catalog, providerConfigsForTest(t, configs), nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx := newTestContext()
			ctx.SetValue(schemas.BifrostContextKeyIntegrationType, tc.integration)
			ctx.SetValue(schemas.BifrostContextKeyCompatConvertDecisionToResponses, tc.emulate)
			req := &schemas.BifrostRequest{RequestType: schemas.DecisionRequest, DecisionRequest: &schemas.BifrostDecisionRequest{Model: tc.model}}
			if err := plugin.PreRequestHook(ctx, req); err != nil {
				t.Fatal(err)
			}
			provider, _, fallbacks := req.GetRequestFields()
			if tc.eligible {
				if provider != "" || !strings.Contains(req.ProviderResolutionError, "more than one provider") {
					t.Fatalf("expected ambiguous model, got provider %q, reason %q", provider, req.ProviderResolutionError)
				}
			} else if provider != "alternative" || len(fallbacks) != 0 || req.ProviderResolutionError != "" {
				t.Fatalf("expected only alternative, got provider %q, fallbacks %v, reason %q", provider, fallbacks, req.ProviderResolutionError)
			}
		})
	}
}

// TestPreRequestHookDecisionEmulationOnReusedContext pins the candidates a reused context gets as
// the compat plugin rewrites its configured emulation flag on each decision request: enabled, a
// responses-only custom provider makes the bare model ambiguous; disabled, the provider that
// allows decisions is picked; and the caller's explicit override still counts while the config
// is off.
func TestPreRequestHookDecisionEmulationOnReusedContext(t *testing.T) {
	catalog := testCatalog(t)
	live := customProvidersForTest(t, map[schemas.ModelProvider]bool{"aaa_gated": false}, "aaa_gated")
	catalog.UpsertLive("aaa_gated", "aaa_gated-key", false, []string{"shared-model"})
	plugin, err := Init(catalog, live, nil)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	ctx := newTestContext()
	ctx.SetValue(schemas.BifrostContextKeyRoutingAllowedProviders, []schemas.ModelProvider{schemas.Azure, "aaa_gated"})
	const ambiguous = "decision model shared-model is served by more than one provider (aaa_gated, azure); send it as provider/model, for example aaa_gated/shared-model, or add a router that sets the provider"

	for _, step := range []struct {
		name         string
		configured   bool
		override     bool
		wantProvider schemas.ModelProvider
		wantReason   string
	}{
		{name: "config enabled", configured: true, wantReason: ambiguous},
		{name: "config disabled", wantProvider: schemas.Azure},
		{name: "config disabled, caller override", override: true, wantReason: ambiguous},
	} {
		ctx.SetValue(schemas.BifrostContextKeyCompatConfiguredDecisionEmulation, step.configured)
		if step.override {
			ctx.SetValue(schemas.BifrostContextKeyCompatConvertDecisionToResponses, true)
		}
		req := &schemas.BifrostRequest{
			RequestType:     schemas.DecisionRequest,
			DecisionRequest: &schemas.BifrostDecisionRequest{Model: "shared-model"},
		}
		if err := plugin.PreRequestHook(ctx, req); err != nil {
			t.Fatalf("%s: PreRequestHook: %v", step.name, err)
		}
		provider, _, _ := req.GetRequestFields()
		if provider != step.wantProvider || req.ProviderResolutionError != step.wantReason {
			t.Fatalf("%s: provider %q, resolution error %q; want %q, %q", step.name, provider, req.ProviderResolutionError, step.wantProvider, step.wantReason)
		}
	}
}

// customProvidersForTest returns a live store holding a custom provider (base openai) for each
// entry of custom, whose allowed_requests permit list-models, decisions when the value is true,
// and responses when the provider is listed in responses.
func customProvidersForTest(t *testing.T, custom map[schemas.ModelProvider]bool, responses ...schemas.ModelProvider) *livestore.Store {
	t.Helper()
	configs := make(map[schemas.ModelProvider]*schemas.CustomProviderConfig, len(custom))
	for name, decisions := range custom {
		configs[name] = &schemas.CustomProviderConfig{
			BaseProviderType: schemas.OpenAI,
			AllowedRequests:  &schemas.AllowedRequests{ListModels: true, Decision: decisions, Responses: slices.Contains(responses, name)},
		}
	}
	return providerConfigsForTest(t, configs)
}

func providerConfigsForTest(t *testing.T, custom map[schemas.ModelProvider]*schemas.CustomProviderConfig) *livestore.Store {
	t.Helper()
	store, err := livestore.New()
	if err != nil {
		t.Fatalf("livestore: %v", err)
	}
	t.Cleanup(store.Close)
	recs := make([]livestore.Record, 0, len(custom))
	for name, cfg := range custom {
		recs = append(recs, livestore.Rec(store.Collections.Providers, &registry.Provider{
			Name:   name,
			Config: configstore.ProviderConfig{CustomProviderConfig: cfg},
		}))
	}
	if err := store.LoadRecords(context.Background(), recs); err != nil {
		t.Fatalf("load providers: %v", err)
	}
	return store
}

// TestKeySelectionBypass pins the resolution of a request that skips key selection (Claude Code
// OAuth passthrough, issue #5792). Such a request is pinned to the provider of the route it came in
// on only when the catalog cannot resolve the model, because a zero-key passthrough provider never
// appears in the catalog. Whenever the catalog does resolve, its pick, candidates and fallbacks are
// unchanged, and a routing allowlist that excludes the route's provider prevents the pin.
func TestKeySelectionBypass(t *testing.T) {
	everyCandidate := []schemas.ModelProvider{schemas.Anthropic, schemas.Azure, schemas.OpenAI}
	for _, tc := range []struct {
		name           string
		model          string
		skip           bool
		integration    string
		allowed        []schemas.ModelProvider
		wantSelected   schemas.ModelProvider
		wantCandidates []schemas.ModelProvider
	}{
		{
			name:         "a bare model on the anthropic route resolves to anthropic although the catalog has no provider for it",
			model:        "claude-sonnet-4-6",
			skip:         true,
			integration:  "anthropic",
			wantSelected: schemas.Anthropic,
		},
		{
			name:           "on the anthropic route the catalog pick and its candidates stand when the catalog serves the model",
			model:          "shared-model",
			skip:           true,
			integration:    "anthropic",
			wantSelected:   schemas.Anthropic,
			wantCandidates: everyCandidate,
		},
		{
			name:           "on the anthropic route a model only another provider serves still resolves to that provider",
			model:          "solo-model",
			skip:           true,
			integration:    "anthropic",
			wantSelected:   schemas.OpenAI,
			wantCandidates: []schemas.ModelProvider{schemas.OpenAI},
		},
		{
			name:           "an allowlist that prunes the catalog's candidates still leaves the allowed one to the catalog",
			model:          "shared-model",
			skip:           true,
			integration:    "anthropic",
			allowed:        []schemas.ModelProvider{schemas.Azure},
			wantSelected:   schemas.Azure,
			wantCandidates: []schemas.ModelProvider{schemas.Azure},
		},
		{
			name:         "an allowlist that prunes every candidate but allows the route's provider pins to it",
			model:        "solo-model",
			skip:         true,
			integration:  "anthropic",
			allowed:      []schemas.ModelProvider{schemas.Anthropic},
			wantSelected: schemas.Anthropic,
		},
		{
			name:        "an allowlist that excludes the route's provider prevents the pin",
			model:       "claude-sonnet-4-6",
			skip:        true,
			integration: "anthropic",
			allowed:     []schemas.ModelProvider{schemas.Bedrock},
		},
		{
			name:        "without the flag a model the catalog does not serve still resolves to nothing",
			model:       "claude-sonnet-4-6",
			integration: "anthropic",
		},
		{
			name:        "a route with no canonical provider falls through to the catalog",
			model:       "claude-sonnet-4-6",
			skip:        true,
			integration: "langchain",
		},
		{
			name:           "a request with no route falls through to the catalog",
			model:          "shared-model",
			skip:           true,
			wantSelected:   schemas.Anthropic,
			wantCandidates: everyCandidate,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newTestContext()
			if tc.skip {
				ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
			}
			if tc.integration != "" {
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, tc.integration)
			}
			if tc.allowed != nil {
				ctx.SetValue(schemas.BifrostContextKeyRoutingAllowedProviders, tc.allowed)
			}
			selected, candidates := ResolveProviderFromCatalog(ctx, testCatalog(t), tc.model)
			if selected != tc.wantSelected {
				t.Fatalf("selected %q, want %q", selected, tc.wantSelected)
			}
			if !slices.Equal(candidates, tc.wantCandidates) {
				t.Fatalf("candidates %v, want %v", candidates, tc.wantCandidates)
			}
		})
	}

	runHook := func(t *testing.T, model string) (*schemas.BifrostContext, *schemas.BifrostRequest) {
		t.Helper()
		plugin, err := Init(testCatalog(t), nil, nil)
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		ctx := newTestContext()
		ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
		ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
		req := &schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionRequest,
			ChatRequest: &schemas.BifrostChatRequest{Model: model},
		}
		if err := plugin.PreRequestHook(ctx, req); err != nil {
			t.Fatalf("PreRequestHook: %v", err)
		}
		return ctx, req
	}

	t.Run("the hook pins the provider, adds no fallbacks and logs the pin rather than a catalog pick", func(t *testing.T) {
		ctx, req := runHook(t, "claude-sonnet-4-6")
		provider, _, fallbacks := req.GetRequestFields()
		if provider != schemas.Anthropic || len(fallbacks) != 0 {
			t.Fatalf("got provider %q with fallbacks %v, want anthropic with none", provider, fallbacks)
		}
		requireLog(t, ctx, "key selection is bypassed, so pinned to the integration's provider anthropic")
		for _, message := range catalogLogs(ctx) {
			if strings.Contains(message, "options in model catalog") || strings.Contains(message, "request will fail provider validation") {
				t.Fatalf("the pin was logged as a catalog pick or a failure: %q", message)
			}
		}
		engines, _ := ctx.Value(schemas.BifrostContextKeyRoutingEnginesUsed).([]string)
		if !slices.Contains(engines, schemas.RoutingEngineModelCatalog) {
			t.Fatalf("model-catalog not recorded as a routing engine used: %v", engines)
		}
	})

	t.Run("with the flag set a model the catalog serves keeps its catalog fallbacks and is not logged as a pin", func(t *testing.T) {
		ctx, req := runHook(t, "shared-model")
		provider, _, fallbacks := req.GetRequestFields()
		if provider != schemas.Anthropic {
			t.Fatalf("got provider %q, want anthropic", provider)
		}
		got := make([]schemas.ModelProvider, len(fallbacks))
		for i, fb := range fallbacks {
			got[i] = fb.Provider
		}
		if !slices.Equal(got, []schemas.ModelProvider{schemas.Azure, schemas.OpenAI}) {
			t.Fatalf("fallbacks %v, want [azure openai]", got)
		}
		requireLog(t, ctx, "found 3 options in model catalog")
		for _, message := range catalogLogs(ctx) {
			if strings.Contains(message, "key selection is bypassed") {
				t.Fatalf("a catalog pick was logged as a pin: %q", message)
			}
		}
	})
}

// catalogForTest returns a test model catalog that is cleaned up when the test
// ends, failing the test if it cannot be built.
func catalogForTest(t testing.TB, baseModelIndex map[string]string) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalog(baseModelIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}
