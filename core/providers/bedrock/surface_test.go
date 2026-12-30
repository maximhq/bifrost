package bedrock

import (
	"context"
	"reflect"
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

func surfaceTestCtx() *schemas.BifrostContext {
	return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
}

// withAlias returns a context carrying a resolved alias, optionally with a
// per-deployment inference profile ARN.
func withAlias(aliasKey, modelID, profileARN string) *schemas.BifrostContext {
	ctx := surfaceTestCtx()
	cfg := &schemas.AliasConfig{ModelID: modelID}
	if profileARN != "" {
		cfg.BedrockAliasCfg = &schemas.BedrockAliasCfg{InferenceProfileARN: schemas.NewSecretVar(profileARN)}
	}
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: aliasKey, Config: cfg})
	return ctx
}

func keyWithARN(arn string) schemas.Key {
	if arn == "" {
		return schemas.Key{}
	}
	return schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{ARN: schemas.NewSecretVar(arn)}}
}

// installCaps registers a datasheet stub for the duration of the test.
func installCaps(t *testing.T, rows map[schemas.ModelProvider]map[string][]schemas.BedrockAPI) {
	t.Helper()
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		apis, ok := rows[provider][model]
		if !ok {
			return nil
		}
		return &schemas.ModelCapabilities{BedrockAPIs: apis}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
}

const (
	appProfileARN    = "arn:aws:bedrock:us-east-1:791152688819:application-inference-profile"
	appProfileFullID = "arn:aws:bedrock:us-east-1:791152688819:application-inference-profile/3dnkdwuaalc7"
	sysProfileARN    = "arn:aws:bedrock:us-east-1:791152688819:inference-profile"
)

func TestBedrockARNResourceType(t *testing.T) {
	cases := []struct {
		arn  string
		want string
	}{
		{appProfileARN, "application-inference-profile"},
		{appProfileFullID, "application-inference-profile"},
		{sysProfileARN, "inference-profile"},
		{"arn:aws:bedrock:us-east-1:123:inference-profile/global.openai.gpt-5.6-luna", "inference-profile"},
		{"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-v2", "foundation-model"},
		// Not ARNs.
		{"openai.gpt-5.6-luna", ""},
		{"3dnkdwuaalc7", ""},
		{"", ""},
		// Malformed: too few segments to carry a resource type.
		{"arn:aws:bedrock:us-east-1", ""},
	}
	for _, tc := range cases {
		if got := bedrockARNResourceType(tc.arn); got != tc.want {
			t.Errorf("bedrockARNResourceType(%q) = %q, want %q", tc.arn, got, tc.want)
		}
	}
}

// A system-defined profile ARN must not be mistaken for an application profile:
// "inference-profile" is a suffix of "application-inference-profile", so a
// substring test would divert cross-region configs to the wrong endpoint.
func TestIsApplicationInferenceProfileARN(t *testing.T) {
	if !isApplicationInferenceProfileARN(appProfileARN) {
		t.Error("application profile ARN should be recognised")
	}
	if isApplicationInferenceProfileARN(sysProfileARN) {
		t.Error("system-defined profile ARN must NOT be treated as an application profile")
	}
	if isApplicationInferenceProfileARN("arn:aws:bedrock:us-east-1:123:inference-profile/us.anthropic.claude-opus-4-8") {
		t.Error("system-defined profile ARN with resource id must NOT match")
	}
}

func TestHasBedrockCrossRegionPrefix(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		{"us.anthropic.claude-opus-4-8", true},
		{"eu.amazon.nova-pro-v1:0", true},
		{"apac.anthropic.claude-3-5-sonnet-20241022-v2:0", true},
		{"au.anthropic.claude-opus-4-6-v1", true},
		{"jp.anthropic.claude-haiku-4-5-20251001-v1:0", true},
		{"global.openai.gpt-5.6-luna", true},
		{"us-gov.anthropic.claude-opus-4-8", true},
		{"in.openai.gpt-5.6-luna", true},
		// Region prefix is Bifrost syntax, stripped before the check.
		{"us-west-2/global.xai.grok-4.6", true},
		{"us-gov-west-1/openai.gpt-oss-120b", false},
		// Vendor segments must not be mistaken for geo prefixes.
		{"openai.gpt-5.6-luna", false},
		{"xai.grok-4.6", false},
		{"anthropic.claude-opus-5", false},
		{"amazon.titan-text-express-v1", false},
		{"3dnkdwuaalc7", false},
	}
	for _, tc := range cases {
		if got := hasBedrockCrossRegionPrefix(tc.model); got != tc.want {
			t.Errorf("hasBedrockCrossRegionPrefix(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

// AWS CountTokens takes only a foundation-model id, so a cross-region profile id is
// counted as the model it routes to.
func TestBedrockFoundationModelID(t *testing.T) {
	cases := []struct {
		model string
		want  string
	}{
		{"global.anthropic.claude-sonnet-4-6", "anthropic.claude-sonnet-4-6"},
		{"us.anthropic.claude-opus-4-8", "anthropic.claude-opus-4-8"},
		{"eu.amazon.nova-pro-v1:0", "amazon.nova-pro-v1:0"},
		{"apac.anthropic.claude-3-5-sonnet-20241022-v2:0", "anthropic.claude-3-5-sonnet-20241022-v2:0"},
		{"au.anthropic.claude-opus-4-6-v1", "anthropic.claude-opus-4-6-v1"},
		{"jp.anthropic.claude-haiku-4-5-20251001-v1:0", "anthropic.claude-haiku-4-5-20251001-v1:0"},
		{"us-gov.anthropic.claude-opus-4-8", "anthropic.claude-opus-4-8"},
		{"in.openai.gpt-5.6-luna", "openai.gpt-5.6-luna"},
		// The Bifrost region prefix stays in front of the foundation id.
		{"us-west-2/global.anthropic.claude-sonnet-4-6", "us-west-2/anthropic.claude-sonnet-4-6"},
		// Already a foundation id, or not a model id at all: unchanged.
		{"anthropic.claude-sonnet-4-6", "anthropic.claude-sonnet-4-6"},
		{"us-west-2/anthropic.claude-sonnet-4-6", "us-west-2/anthropic.claude-sonnet-4-6"},
		{"openai.gpt-5.6-luna", "openai.gpt-5.6-luna"},
		{"3dnkdwuaalc7", "3dnkdwuaalc7"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := bedrockFoundationModelID(tc.model); got != tc.want {
			t.Errorf("bedrockFoundationModelID(%q) = %q, want %q", tc.model, got, tc.want)
		}
	}
}

func TestResolveBedrockSurface(t *testing.T) {
	cases := []struct {
		name       string
		ctx        *schemas.BifrostContext
		key        schemas.Key
		model      string
		wantMantle bool
		wantReason bedrockSurfaceReason
	}{
		{
			// The reported bug: an alias-level application profile on a gpt model.
			// AWS rejects application profiles on Responses/ChatCompletions on both
			// endpoints, so Converse on bedrock-runtime is the only surface.
			name:       "alias application profile pins runtime",
			ctx:        withAlias("gpt-model", "3dnkdwuaalc7", appProfileARN),
			model:      "3dnkdwuaalc7",
			wantMantle: false,
			wantReason: reasonApplicationProfile,
		},
		{
			// A system-defined profile ARN is not an application profile and must
			// not trigger the divert.
			name:       "alias system profile does not pin runtime",
			ctx:        withAlias("gpt-model", "openai.gpt-5.6-luna", sysProfileARN),
			model:      "openai.gpt-5.6-luna",
			wantMantle: true,
			wantReason: reasonModelFamilyFallback,
		},
		{
			name:       "key application profile pins runtime for an opaque id",
			ctx:        withAlias("claude-alias", "abc12xyz", ""),
			key:        keyWithARN(appProfileARN),
			model:      "abc12xyz",
			wantMantle: false,
			wantReason: reasonApplicationProfile,
		},
		{
			// A key-level ARN diverts exactly like an alias-level one when the
			// deployment names a profile resource id. The alias key naming a gpt
			// model must not pull it back to mantle.
			name:       "key application profile diverts a gpt-named alias",
			ctx:        withAlias("gpt-5.6-luna", "3dnkdwuaalc7", ""),
			key:        keyWithARN(appProfileARN),
			model:      "3dnkdwuaalc7",
			wantMantle: false,
			wantReason: reasonApplicationProfile,
		},
		{
			// Grok on Converse: mantle has no cross-region identifiers, so this
			// 404s there today.
			name:       "cross-region grok id pins runtime",
			ctx:        surfaceTestCtx(),
			model:      "us.xai.grok-4.6",
			wantMantle: false,
			wantReason: reasonCrossRegionIdentifier,
		},
		{
			name:       "cross-region gpt id pins runtime",
			ctx:        surfaceTestCtx(),
			model:      "global.openai.gpt-5.6-luna",
			wantMantle: false,
			wantReason: reasonCrossRegionIdentifier,
		},
		{
			// The existing-user case: a bare mantle id stays on mantle.
			name:       "bare mantle id stays on mantle",
			ctx:        withAlias("gpt-model", "openai.gpt-5.6-luna", ""),
			model:      "openai.gpt-5.6-luna",
			wantMantle: true,
			wantReason: reasonModelFamilyFallback,
		},
		{
			name:       "claude stays on runtime",
			ctx:        surfaceTestCtx(),
			model:      "anthropic.claude-opus-5",
			wantMantle: false,
			wantReason: reasonModelFamilyFallback,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveBedrockSurface(tc.ctx, tc.key, tc.model)
			if got.isMantle() != tc.wantMantle {
				t.Errorf("isMantle = %v, want %v (reason %q)", got.isMantle(), tc.wantMantle, got.reason)
			}
			if got.reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", got.reason, tc.wantReason)
			}
		})
	}
}

func TestResolveBedrockSurfaceDatasheet(t *testing.T) {
	installCaps(t, map[schemas.ModelProvider]map[string][]schemas.BedrockAPI{
		schemas.Bedrock: {
			// Runtime-only: a Converse model the family match would not divert.
			"amazon.nova-pro-v1:0": {schemas.BedrockAPIConverse},
			// Ambiguous — rows on both providers, as Claude and gpt-oss really have.
			"anthropic.claude-opus-5": {schemas.BedrockAPIConverse, schemas.BedrockAPIMessages},
			"openai.gpt-oss-120b":     {schemas.BedrockAPIConverse},
		},
		schemas.BedrockMantle: {
			"google.gemma-4-31b":      {schemas.BedrockAPIChatCompletions, schemas.BedrockAPIResponses},
			"anthropic.claude-opus-5": {schemas.BedrockAPIResponses},
			"openai.gpt-oss-120b":     {schemas.BedrockAPIChatCompletions},
		},
	})

	cases := []struct {
		name       string
		model      string
		wantMantle bool
		wantReason bedrockSurfaceReason
	}{
		{"runtime-only row decides", "amazon.nova-pro-v1:0", false, reasonDatasheetRuntimeOnly},
		{"mantle-only row decides", "google.gemma-4-31b", true, reasonDatasheetMantleOnly},
		// Rows on both providers are not a signal: falling through to the family
		// match is what keeps Claude on Converse and gpt-oss on mantle.
		{"both rows fall through to family (claude)", "anthropic.claude-opus-5", false, reasonModelFamilyFallback},
		{"both rows fall through to family (gpt-oss)", "openai.gpt-oss-120b", true, reasonModelFamilyFallback},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveBedrockSurface(surfaceTestCtx(), schemas.Key{}, tc.model)
			if got.isMantle() != tc.wantMantle || got.reason != tc.wantReason {
				t.Errorf("got (mantle=%v, reason=%q), want (mantle=%v, reason=%q)",
					got.isMantle(), got.reason, tc.wantMantle, tc.wantReason)
			}
		})
	}
}

// Unrecognised API names must be skipped, not treated as a claim: the datasheet
// ships ahead of the binaries that read it.
func TestResolveBedrockSurfaceIgnoresUnknownAPIs(t *testing.T) {
	installCaps(t, map[schemas.ModelProvider]map[string][]schemas.BedrockAPI{
		schemas.Bedrock: {"openai.gpt-5.6-luna": {schemas.BedrockAPI("batch")}},
	})
	got := resolveBedrockSurface(surfaceTestCtx(), schemas.Key{}, "openai.gpt-5.6-luna")
	if !got.isMantle() || got.reason != reasonModelFamilyFallback {
		t.Errorf("unknown API should not decide: got (mantle=%v, reason=%q)", got.isMantle(), got.reason)
	}
}

// Back-compat lock. With no datasheet installed, every identifier that is not a
// cross-region id or an ARN must route exactly where isMantleModel sends it
// today. Cross-region ids are the one deliberate change: they 404 on mantle, so
// no working configuration can depend on the old answer.
func TestResolveBedrockSurfaceBackCompat(t *testing.T) {
	models := []string{
		"gpt-oss-120b", "openai.gpt-oss-20b", "gpt-oss-safeguard-120b",
		"gpt-5.5", "openai.gpt-5.4", "openai.gpt-5.6-luna",
		"gemma-4-31b", "google.gemma-4-e2b", "gemma-4-26b-a4b",
		"gemma-3-12b-it", "google.gemma-3-27b-it",
		"xai.grok-4.3", "xai.grok-4.6",
		"claude-opus-4-8", "anthropic.claude-3-5-sonnet-20240620-v1:0",
		"amazon.titan-text-express-v1", "amazon.nova-pro-v1:0",
		"meta.llama3-70b-instruct-v1:0", "cohere.command-r-plus-v1:0",
		"3dnkdwuaalc7",
	}
	ctx := surfaceTestCtx()
	for _, model := range models {
		if hasBedrockCrossRegionPrefix(model) || bedrockARNResourceType(model) != "" {
			t.Fatalf("test list must contain no cross-region or ARN ids, got %q", model)
		}
		want := isMantleModel(ctx, model)
		got := resolveBedrockSurface(ctx, schemas.Key{}, model)
		if got.isMantle() != want {
			t.Errorf("%q: surface routed to mantle=%v, but isMantleModel says %v (reason %q)",
				model, got.isMantle(), want, got.reason)
		}
	}
}

// ---- max_output_tokens floor ----

func capsFor(t *testing.T, model string, min *int) schemas.ModelCaps {
	t.Helper()
	if min != nil {
		schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, m string) *schemas.ModelCapabilities {
			if m != model {
				return nil
			}
			return &schemas.ModelCapabilities{MinOutputTokens: min}
		})
		t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	}
	return schemas.ResolveModelCaps(schemas.Bedrock, model)
}

// Bedrock serves the OpenAI family and Grok from an OpenAI-compatible backend
// that rejects max_output_tokens below 16; Claude and Nova return a single token
// happily, so clamping them would silently inflate a legitimate request.
func TestClampMaxTokensFamilyFallback(t *testing.T) {
	cases := []struct {
		model string
		given int
		want  int
	}{
		// Raised to the floor.
		{"openai.gpt-5.6-luna", 1, 16},
		{"global.openai.gpt-5.6-luna", 1, 16},
		{"xai.grok-4.6", 1, 16},
		{"us.xai.grok-4.6", 15, 16},
		// Already at or above the floor — untouched.
		{"openai.gpt-5.6-luna", 16, 16},
		{"openai.gpt-5.6-luna", 4096, 4096},
		// No floor: a 1-token request is valid and must survive.
		{"anthropic.claude-sonnet-4-5-20250929-v1:0", 1, 1},
		{"us.anthropic.claude-opus-4-8", 1, 1},
		{"amazon.nova-pro-v1:0", 1, 1},
		{"meta.llama3-70b-instruct-v1:0", 1, 1},
	}
	for _, tc := range cases {
		caps := capsFor(t, tc.model, nil)
		got := clampMaxTokens(surfaceTestCtx(), &tc.given, caps)
		if got == nil || *got != tc.want {
			t.Errorf("clampMaxTokens(%d, %q) = %v, want %d", tc.given, tc.model, got, tc.want)
		}
	}
}

// The datasheet is authoritative over the family guess, in both directions.
func TestClampMaxTokensDatasheetOverridesFamily(t *testing.T) {
	t.Run("raises a model the family guess would not", func(t *testing.T) {
		floor := 32
		caps := capsFor(t, "amazon.nova-pro-v1:0", &floor)
		given := 1
		if got := clampMaxTokens(surfaceTestCtx(), &given, caps); got == nil || *got != 32 {
			t.Errorf("got %v, want 32", got)
		}
	})
	t.Run("clears the floor the family guess would apply", func(t *testing.T) {
		floor := 0
		caps := capsFor(t, "openai.gpt-5.6-luna", &floor)
		given := 1
		if got := clampMaxTokens(surfaceTestCtx(), &given, caps); got == nil || *got != 1 {
			t.Errorf("got %v, want 1 (datasheet says no floor)", got)
		}
	})
}

func TestClampMaxTokensNil(t *testing.T) {
	if got := clampMaxTokens(surfaceTestCtx(), nil, capsFor(t, "openai.gpt-5.6-luna", nil)); got != nil {
		t.Errorf("nil max tokens should stay nil, got %v", got)
	}
}

// An application inference profile alias carries an opaque resource id as its
// model_id, so the floor has to be recognised from the alias chain rather than
// the wire id alone — this is the reported Claude Code configuration.
func TestClampMaxTokensRecognisesAliasedProfile(t *testing.T) {
	given := 1
	t.Run("alias key names the model", func(t *testing.T) {
		ctx := withAlias("gpt-5.6-luna", "3dnkdwuaalc7", appProfileARN)
		caps := schemas.ResolveModelCaps(schemas.Bedrock, schemas.ResolveCanonicalModel(ctx, "3dnkdwuaalc7"))
		if got := clampMaxTokens(ctx, &given, caps); got == nil || *got != 16 {
			t.Errorf("got %v, want 16", got)
		}
	})
	t.Run("opaque id with no alias has no floor to find", func(t *testing.T) {
		ctx := surfaceTestCtx()
		caps := schemas.ResolveModelCaps(schemas.Bedrock, "3dnkdwuaalc7")
		if got := clampMaxTokens(ctx, &given, caps); got == nil || *got != 1 {
			t.Errorf("got %v, want 1 (nothing identifies the model)", got)
		}
	})
}

// ---- Converse reasoning shape ----

// reasoningFields converts a Responses request and returns the
// additionalModelRequestFields the Converse body would carry.
func reasoningFields(t *testing.T, ctx *schemas.BifrostContext, model string, reasoning *schemas.ResponsesParametersReasoning) map[string]any {
	t.Helper()
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    model,
		Input:    []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
		Params:   &schemas.ResponsesParameters{Reasoning: reasoning},
	}
	out, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("convert %q: %v", model, err)
	}
	if out.AdditionalModelRequestFields == nil {
		return map[string]any{}
	}
	return out.AdditionalModelRequestFields.ToMap()
}

// gpt-5.6 accepts only additionalModelRequestFields.reasoning={effort} and
// rejects Nova's reasoningConfig outright; Grok accepts every shape but honors
// only this one. GLM needs the flat reasoning_effort field. Models that reject
// or ignore the effort fields get neither shape.
func TestConverseReasoningShape(t *testing.T) {
	effort := func(e string) *schemas.ResponsesParametersReasoning {
		return &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr(e)}
	}
	summaryOnly := &schemas.ResponsesParametersReasoning{Summary: new("auto")}
	cases := []struct {
		name      string
		model     string
		reasoning *schemas.ResponsesParametersReasoning
		wantKey   string // "" ⇒ nothing emitted
		wantValue any
	}{
		{"openai effort high", "global.openai.gpt-5.6-luna", effort("high"), "reasoning", map[string]any{"effort": "high"}},
		{"grok effort high", "us.xai.grok-4.6", effort("high"), "reasoning", map[string]any{"effort": "high"}},
		// minimal is rejected by both; the ladder snaps it to the nearest rung.
		{"openai effort minimal snaps to low", "global.openai.gpt-5.6-luna", effort("minimal"), "reasoning", map[string]any{"effort": "low"}},
		{"grok effort minimal snaps to low", "us.xai.grok-4.6", effort("minimal"), "reasoning", map[string]any{"effort": "low"}},
		// max is accepted by gpt but rejected by Grok, which tops out at xhigh.
		{"openai effort max kept", "global.openai.gpt-5.6-luna", effort("max"), "reasoning", map[string]any{"effort": "max"}},
		{"grok effort max snaps to xhigh", "us.xai.grok-4.6", effort("max"), "reasoning", map[string]any{"effort": "xhigh"}},
		// Disable must use the honored shape — reasoningConfig is ignored by Grok,
		// so the caller would silently keep getting (and paying for) reasoning.
		{"openai effort none", "global.openai.gpt-5.6-luna", effort("none"), "reasoning", map[string]any{"effort": "none"}},
		{"grok effort none", "us.xai.grok-4.6", effort("none"), "reasoning", map[string]any{"effort": "none"}},
		{"openai effort omitted", "global.openai.gpt-5.6-luna", summaryOnly, "", nil},
		{"grok effort omitted", "us.xai.grok-4.6", summaryOnly, "", nil},
		{"kimi effort omitted", "global.moonshotai.kimi-k3.1", summaryOnly, "", nil},
		{"glm effort omitted", "global.zai.glm-5.3", summaryOnly, "", nil},
		{"glm effort high", "zai.glm-5", effort("high"), "reasoning_effort", "high"},
		{"glm effort none omitted", "zai.glm-5", effort("none"), "", nil},
		// Amazon Ergo takes the same block but cannot turn reasoning off and rejects "minimal".
		{"ergo effort high", "global.amazon.ergo-1.0", effort("high"), "reasoning", map[string]any{"effort": "high"}},
		{"ergo us profile effort max", "us.amazon.ergo-1.0", effort("max"), "reasoning", map[string]any{"effort": "max"}},
		{"ergo effort minimal snaps to low", "global.amazon.ergo-1.0", effort("minimal"), "reasoning", map[string]any{"effort": "low"}},
		{"ergo effort none sends nothing", "global.amazon.ergo-1.0", effort("none"), "", nil},
		// Families whose reasoning Converse cannot express get nothing at all.
		{"deepseek gets nothing", "us.deepseek.r1-v1:0", effort("high"), "", nil},
		{"qwen gets nothing", "qwen.qwen3-32b-v1:0", effort("high"), "", nil},
		{"gemma gets nothing", "google.gemma-3-12b-it", effort("high"), "", nil},
		{"deepseek disable gets nothing", "us.deepseek.r1-v1:0", effort("none"), "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := reasoningFields(t, surfaceTestCtx(), tc.model, tc.reasoning)
			if _, hasNova := fields["reasoningConfig"]; hasNova {
				t.Errorf("must never send Nova's reasoningConfig to %q: %v", tc.model, fields)
			}
			if tc.wantKey == "" {
				if len(fields) != 0 {
					t.Errorf("expected no additionalModelRequestFields, got %v", fields)
				}
				return
			}
			got, ok := fields[tc.wantKey]
			if !ok {
				t.Fatalf("missing %q in %v", tc.wantKey, fields)
			}
			if !reflect.DeepEqual(got, tc.wantValue) {
				t.Errorf("%s = %v, want %v", tc.wantKey, got, tc.wantValue)
			}
		})
	}
}

// The chat route reaches the same Converse field as Responses.
func TestConverseChatReasoningEffortErgo(t *testing.T) {
	cases := []struct {
		effort     string
		wantEffort string // "" ⇒ no reasoning field
	}{
		{"high", "high"},
		{"xhigh", "xhigh"},
		{"minimal", "low"},
		{"none", ""},
	}
	for _, tc := range cases {
		t.Run(tc.effort, func(t *testing.T) {
			out, err := ToBedrockChatCompletionRequest(surfaceTestCtx(), &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    "global.amazon.ergo-1.0",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
				Params:   &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr(tc.effort)}},
			})
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			fields := map[string]any{}
			if out.AdditionalModelRequestFields != nil {
				fields = out.AdditionalModelRequestFields.ToMap()
			}
			got, ok := fields["reasoning"]
			if tc.wantEffort == "" {
				if ok {
					t.Fatalf("expected no reasoning field, got %v", fields)
				}
				return
			}
			if m, _ := got.(map[string]any); m["effort"] != tc.wantEffort {
				t.Errorf("effort = %v, want %q (fields %v)", got, tc.wantEffort, fields)
			}
		})
	}
}

// Anthropic and Nova keep their own shapes.
func TestConverseReasoningLeavesAnthropicAndNovaAlone(t *testing.T) {
	r := &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")}
	if f := reasoningFields(t, surfaceTestCtx(), "us.anthropic.claude-sonnet-4-5-20250929-v1:0", r); f["thinking"] == nil {
		t.Errorf("anthropic should still get thinking, got %v", f)
	}
	if f := reasoningFields(t, surfaceTestCtx(), "us.amazon.nova-pro-v1:0", r); f["reasoningConfig"] == nil {
		t.Errorf("nova should still get reasoningConfig, got %v", f)
	}
}

// An alias or application inference profile hides the family behind an opaque
// wire id. IsOpenAIModelFamily walks the alias chain by itself, but IsGrokModel
// is a bare substring match, so passing the raw request model dropped reasoning
// for aliased Grok entirely — enabled and disabled alike.
func TestConverseReasoningResolvesAliasedGrok(t *testing.T) {
	aliasedGrok := func(t *testing.T) *schemas.BifrostContext {
		t.Helper()
		ctx := withAlias("my-grok", "3dnkdwuaalc7", appProfileARN)
		ra := schemas.GetResolvedAlias(ctx)
		name := "grok-4.6"
		ra.Config.ModelName = &name
		return ctx
	}
	cases := []struct {
		name       string
		effort     string
		wantEffort string
	}{
		{"enabled", "high", "high"},
		{"clamped to grok's ladder", "max", "xhigh"},
		{"disabled", "none", "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := reasoningFields(t, aliasedGrok(t), "3dnkdwuaalc7",
				&schemas.ResponsesParametersReasoning{Effort: schemas.Ptr(tc.effort)})
			got, ok := fields["reasoning"]
			if !ok {
				t.Fatalf("aliased Grok must still get a reasoning field, got %v", fields)
			}
			if m, _ := got.(map[string]any); m["effort"] != tc.wantEffort {
				t.Errorf("effort = %v, want %q", m["effort"], tc.wantEffort)
			}
		})
	}
}

// The same alias shape must keep the OpenAI arm working (it resolves via the
// alias chain rather than the wire id too).
func TestConverseReasoningResolvesAliasedOpenAI(t *testing.T) {
	ctx := withAlias("my-gpt", "3dnkdwuaalc7", appProfileARN)
	ra := schemas.GetResolvedAlias(ctx)
	name := "gpt-5.6-luna"
	ra.Config.ModelName = &name
	fields := reasoningFields(t, ctx, "3dnkdwuaalc7",
		&schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("max")})
	got, ok := fields["reasoning"]
	if !ok {
		t.Fatalf("aliased gpt must get a reasoning field, got %v", fields)
	}
	// gpt accepts "max"; only Grok clamps it.
	if m, _ := got.(map[string]any); m["effort"] != "max" {
		t.Errorf("effort = %v, want max", m["effort"])
	}
}

// A profile ARN is a prefix joined as {arn}/{model_id}, so it only applies to a
// deployment whose model_id is the profile's resource id. A key-level ARN spans
// every model on the credential, so a deployment naming a real model must keep
// routing exactly as it did before the ARN existed — AWS rejects the
// concatenated identifier ("The provided model identifier is invalid").
func TestApplicationProfileOnlyDivertsProfileResourceIDs(t *testing.T) {
	cases := []struct {
		name       string
		modelID    string
		wantMantle bool
		wantReason bedrockSurfaceReason
	}{
		{"profile resource id diverts", "3dnkdwuaalc7", false, reasonApplicationProfile},
		{"short profile id diverts", "abc12xyz", false, reasonApplicationProfile},
		// Real model ids on the same key are untouched by its profile ARN.
		{"mantle model id stays on mantle", "openai.gpt-5.6-luna", true, reasonModelFamilyFallback},
		{"gemma-4 stays on mantle", "gemma-4-31b", true, reasonModelFamilyFallback},
		{"grok id stays on mantle", "xai.grok-4.6", true, reasonModelFamilyFallback},
		{"claude id stays on runtime", "anthropic.claude-opus-4-8", false, reasonModelFamilyFallback},
		{"versioned id stays put", "qwen.qwen3-32b-v1:0", false, reasonModelFamilyFallback},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, level := range []string{"key", "alias"} {
				ctx, key := surfaceTestCtx(), schemas.Key{}
				if level == "key" {
					key = keyWithARN(appProfileARN)
				} else {
					ctx = withAlias("d", tc.modelID, appProfileARN)
				}
				got := resolveBedrockSurface(ctx, key, tc.modelID)
				if got.isMantle() != tc.wantMantle || got.reason != tc.wantReason {
					t.Errorf("%s-level: got (mantle=%v, %q), want (mantle=%v, %q)",
						level, got.isMantle(), got.reason, tc.wantMantle, tc.wantReason)
				}
			}
		})
	}
}

func TestIsAIPResourceID(t *testing.T) {
	for _, id := range []string{"3dnkdwuaalc7", "53zk8ewxcsfh", "abc12xyz"} {
		if !isAIPResourceID(id) {
			t.Errorf("%q should look like a profile resource id", id)
		}
	}
	for _, id := range []string{
		"openai.gpt-5.6-luna", "anthropic.claude-opus-4-8", "gemma-4-31b",
		"zai.glm-5", "qwen.qwen3-32b-v1:0", "deepseek.v3.2", "us.xai.grok-4.6",
		"moonshotai.kimi-k2-thinking", "amazon.nova-pro-v1:0", "",
	} {
		if isAIPResourceID(id) {
			t.Errorf("%q is a real model id, must not look like a profile resource id", id)
		}
	}
}

// Nothing is published for bedrock_apis on the runtime row yet, so family
// detection is what actually gates the OpenAI-compatible Responses surface
// today. AWS 404s every other family there.
func TestRuntimeServesResponsesFamilyFallback(t *testing.T) {
	optedIn := schemas.Key{UseOpenAIEndpoints: schemas.Ptr(true)}
	cases := []struct {
		model string
		want  bool
	}{
		{"us.openai.gpt-5.6-terra", true},
		{"global.openai.gpt-5.6-luna", true},
		{"global.xai.grok-4.6", true},
		{"us.anthropic.claude-sonnet-4-6", false},
		{"us.deepseek.r1-v1:0", false},
		{"amazon.nova-pro-v1:0", false},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			ctx := surfaceTestCtx()
			surface := resolveBedrockSurface(ctx, optedIn, tc.model)
			if got := runtimeServesOpenAIAPI(ctx, optedIn, surface, tc.model, schemas.BedrockAPIResponses); got != tc.want {
				t.Errorf("runtimeServesOpenAIAPI(%q) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// A published runtime row is authoritative in both directions: it can divert a
// model family detection would not, and hold back one it would.
func TestRuntimeServesResponsesDatasheetWinsOverFamily(t *testing.T) {
	optedIn := schemas.Key{UseOpenAIEndpoints: schemas.Ptr(true)}
	installCaps(t, map[schemas.ModelProvider]map[string][]schemas.BedrockAPI{
		schemas.Bedrock: {
			// Converse-only despite being OpenAI family.
			"us.openai.gpt-5.6-terra": {schemas.BedrockAPIConverse},
			// Serves Responses despite not being a family we would divert.
			"us.anthropic.claude-sonnet-4-6": {schemas.BedrockAPIConverse, schemas.BedrockAPIResponses},
		},
	})
	cases := []struct {
		model string
		want  bool
	}{
		{"us.openai.gpt-5.6-terra", false},
		{"us.anthropic.claude-sonnet-4-6", true},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			ctx := surfaceTestCtx()
			surface := resolveBedrockSurface(ctx, optedIn, tc.model)
			if got := runtimeServesOpenAIAPI(ctx, optedIn, surface, tc.model, schemas.BedrockAPIResponses); got != tc.want {
				t.Errorf("runtimeServesOpenAIAPI(%q) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// An application inference profile is Converse-only. The wire id carries no
// family, so without the guard the alias chain would resolve it to an OpenAI
// name and divert a request AWS cannot serve.
func TestRuntimeServesResponsesNeverDivertsApplicationProfile(t *testing.T) {
	optedIn := keyWithARN(appProfileARN)
	optedIn.UseOpenAIEndpoints = schemas.Ptr(true)
	ctx := withAlias("my-gpt", "3dnkdwuaalc7", appProfileARN)
	name := "gpt-5.6-luna"
	schemas.GetResolvedAlias(ctx).Config.ModelName = &name

	surface := resolveBedrockSurface(ctx, optedIn, "3dnkdwuaalc7")
	if surface.reason != reasonApplicationProfile {
		t.Fatalf("precondition: reason = %q, want %q", surface.reason, reasonApplicationProfile)
	}
	if runtimeServesOpenAIAPI(ctx, optedIn, surface, "3dnkdwuaalc7", schemas.BedrockAPIResponses) {
		t.Error("an application inference profile must stay on Converse")
	}
}

// Mantle has its own Responses path; the runtime surface must never claim it.
func TestRuntimeServesResponsesIgnoresMantleSurface(t *testing.T) {
	optedIn := schemas.Key{UseOpenAIEndpoints: schemas.Ptr(true)}
	ctx := surfaceTestCtx()
	surface := resolveBedrockSurface(ctx, optedIn, "openai.gpt-5.6-terra")
	if !surface.isMantle() {
		t.Fatalf("precondition: bare id should route to mantle, got %q", surface.host)
	}
	if runtimeServesOpenAIAPI(ctx, optedIn, surface, "openai.gpt-5.6-terra", schemas.BedrockAPIResponses) {
		t.Error("a mantle-bound request must not divert to the runtime surface")
	}
}

// The gate reads the canonical name, so an alias whose wire id carries no family
// still diverts.
func TestRuntimeServesResponsesResolvesAliasedModel(t *testing.T) {
	optedIn := schemas.Key{UseOpenAIEndpoints: schemas.Ptr(true)}
	ctx := withAlias("my-gpt", "us.openai.gpt-5.6-terra", "")
	name := "gpt-5.6-terra"
	schemas.GetResolvedAlias(ctx).Config.ModelName = &name

	surface := resolveBedrockSurface(ctx, optedIn, "us.openai.gpt-5.6-terra")
	if !runtimeServesOpenAIAPI(ctx, optedIn, surface, "us.openai.gpt-5.6-terra", schemas.BedrockAPIResponses) {
		t.Error("aliased OpenAI model must divert to the runtime Responses surface")
	}
}

func TestRuntimeOpenAIURL(t *testing.T) {
	if got := (&BedrockProvider{}).runtimeOpenAIURL(nil, "us-east-1", "responses"); got != "https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1/responses" {
		t.Errorf("runtimeOpenAIURL = %q", got)
	}
}

// Opt-in, two states, mirroring use_anthropic_endpoints: off keeps everything on
// Converse, on moves both request types to the OpenAI-compatible surface.
func TestUseOpenAIEndpointsFlag(t *testing.T) {
	const model = "us.openai.gpt-5.6-terra"
	cases := []struct {
		name string
		flag *bool
		want bool
	}{
		{"unset", nil, false},
		{"false", schemas.Ptr(false), false},
		{"true", schemas.Ptr(true), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := surfaceTestCtx()
			key := schemas.Key{UseOpenAIEndpoints: tc.flag}
			surface := resolveBedrockSurface(ctx, key, model)
			for _, api := range []schemas.BedrockAPI{schemas.BedrockAPIResponses, schemas.BedrockAPIChatCompletions} {
				if got := runtimeServesOpenAIAPI(ctx, key, surface, model, api); got != tc.want {
					t.Errorf("%s = %v, want %v", api, got, tc.want)
				}
			}
		})
	}
}

// Namespace tools are an OpenAI Responses wire feature. Only the Mantle
// OpenAI-compatible surface understands them; Converse and the native Anthropic
// Messages surface (Claude on Mantle) do not, so core flattens for those.
func TestSupportsResponsesNamespaceTools(t *testing.T) {
	provider := &BedrockProvider{}
	cases := []struct {
		name  string
		ctx   *schemas.BifrostContext
		key   schemas.Key
		model string
		want  bool
	}{
		{"mantle gpt", surfaceTestCtx(), schemas.Key{}, "openai.gpt-5.6-luna", true},
		{"claude on runtime", surfaceTestCtx(), schemas.Key{}, "anthropic.claude-opus-5", false},
		{"cross-region gpt pins runtime", surfaceTestCtx(), schemas.Key{}, "global.openai.gpt-5.6-luna", false},
		{"application profile pins runtime", withAlias("gpt-model", "3dnkdwuaalc7", appProfileARN), schemas.Key{}, "3dnkdwuaalc7", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := provider.SupportsResponsesNamespaceTools(tc.ctx, tc.key, tc.model); got != tc.want {
				t.Fatalf("SupportsResponsesNamespaceTools(%q) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// An alias-level value wins over the key, matching use_anthropic_endpoints.
func TestUseOpenAIEndpointsAliasOverridesKey(t *testing.T) {
	const model = "us.openai.gpt-5.6-terra"
	ctx := withAlias("my-gpt", model, "")
	schemas.GetResolvedAlias(ctx).Config.UseOpenAIEndpoints = schemas.Ptr(false)

	key := schemas.Key{UseOpenAIEndpoints: schemas.Ptr(true)}
	surface := resolveBedrockSurface(ctx, key, model)
	if runtimeServesOpenAIAPI(ctx, key, surface, model, schemas.BedrockAPIResponses) {
		t.Error("alias false must override key true")
	}
}

// Opting in cannot force a surface the model does not serve: AWS 404s Claude there.
func TestUseOpenAIEndpointsCannotForceUnsupportedModel(t *testing.T) {
	const model = "us.anthropic.claude-sonnet-4-6"
	key := schemas.Key{UseOpenAIEndpoints: schemas.Ptr(true)}
	ctx := surfaceTestCtx()
	surface := resolveBedrockSurface(ctx, key, model)
	if runtimeServesOpenAIAPI(ctx, key, surface, model, schemas.BedrockAPIResponses) {
		t.Error("claude must stay on converse even when opted in")
	}
}

// Nor can it override the application-inference-profile guard.
func TestUseOpenAIEndpointsCannotForceApplicationProfile(t *testing.T) {
	ctx := withAlias("my-gpt", "3dnkdwuaalc7", appProfileARN)
	name := "gpt-5.6-luna"
	schemas.GetResolvedAlias(ctx).Config.ModelName = &name

	key := keyWithARN(appProfileARN)
	key.UseOpenAIEndpoints = schemas.Ptr(true)
	surface := resolveBedrockSurface(ctx, key, "3dnkdwuaalc7")
	if runtimeServesOpenAIAPI(ctx, key, surface, "3dnkdwuaalc7", schemas.BedrockAPIResponses) {
		t.Error("an application inference profile must stay on Converse even when opted in")
	}
}

// The surface decides what the wire can structurally carry, and a datasheet row may
// only narrow within that: on Mantle's OpenAI-compatible path a bedrock_mantle row can
// switch namespace support off, but no row can switch it on for Converse or for the
// Anthropic Messages surface Claude takes on Mantle, because those wires have no
// namespace container to send. A bedrock row saying "supported" must therefore be
// ignored on a Converse-routed attempt (CodeRabbit on #7082).
func TestSupportsResponsesNamespaceToolsDatasheetRow(t *testing.T) {
	rows := map[schemas.ModelProvider]map[string]*bool{
		schemas.BedrockMantle: {
			"openai.gpt-5.6-luna":     new(false), // narrows the Mantle default of true
			"anthropic.claude-opus-5": new(true),  // must not widen the Anthropic Messages surface
		},
		schemas.Bedrock: {
			"anthropic.claude-opus-5": new(true), // must not widen Converse
		},
	}
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		supported, ok := rows[provider][model]
		if !ok {
			return nil
		}
		return &schemas.ModelCapabilities{SupportsNamespaceTools: supported}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	provider := &BedrockProvider{}

	if provider.SupportsResponsesNamespaceTools(surfaceTestCtx(), schemas.Key{}, "openai.gpt-5.6-luna") {
		t.Error("a bedrock_mantle row saying unsupported must narrow the Mantle default")
	}
	if provider.SupportsResponsesNamespaceTools(surfaceTestCtx(), schemas.Key{}, "anthropic.claude-opus-5") {
		t.Error("a bedrock row saying supported must not send namespace containers to Converse")
	}
	// Cross-region id pins Converse; neither row applies.
	if provider.SupportsResponsesNamespaceTools(surfaceTestCtx(), schemas.Key{}, "global.openai.gpt-5.6-luna") {
		t.Error("a Converse-routed attempt must answer false regardless of rows")
	}
}

func TestBedrockCustomToolRoutes(t *testing.T) {
	const model = "global.openai.gpt-6.2-sol"
	p := &BedrockProvider{}
	on := schemas.Key{UseOpenAIEndpoints: schemas.Ptr(true)}
	off := schemas.Key{}
	alias := func(enabled bool) *schemas.BifrostContext {
		ctx := withAlias("sol", model, "")
		schemas.GetResolvedAlias(ctx).Config.UseOpenAIEndpoints = schemas.Ptr(enabled)
		return ctx
	}
	for _, tc := range []struct {
		name  string
		ctx   *schemas.BifrostContext
		key   schemas.Key
		model string
		want  bool
	}{
		{"Converse", surfaceTestCtx(), off, model, false},
		{"Runtime", surfaceTestCtx(), on, model, true},
		{"Mantle", surfaceTestCtx(), off, "openai.gpt-6.2-sol", true},
		{"alias enables Runtime", alias(true), off, model, true},
		{"alias forces Converse", alias(false), on, model, false},
		{"application profile", withAlias("sol", "3dnkdwuaalc7", appProfileARN), on, "3dnkdwuaalc7", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, api := range []schemas.RequestType{schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest, schemas.ResponsesRequest, schemas.ResponsesStreamRequest} {
				if got := p.SupportsCustomTools(tc.ctx, tc.key, tc.model, api); got != tc.want {
					t.Errorf("%s: got %v, want %v", api, got, tc.want)
				}
			}
			if p.SupportsCustomTools(tc.ctx, tc.key, tc.model, schemas.CountTokensRequest) {
				t.Error("count tokens uses Converse")
			}
		})
	}
	installCaps(t, map[schemas.ModelProvider]map[string][]schemas.BedrockAPI{schemas.Bedrock: {model: {schemas.BedrockAPIConverse, schemas.BedrockAPIResponses}}})
	if p.SupportsCustomTools(surfaceTestCtx(), on, model, schemas.ChatCompletionRequest) || !p.SupportsCustomTools(surfaceTestCtx(), on, model, schemas.ResponsesRequest) {
		t.Error("Runtime must support the specific API")
	}
}
