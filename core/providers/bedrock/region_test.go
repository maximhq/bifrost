package bedrock

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseBedrockRegionAndModel(t *testing.T) {
	cases := []struct {
		input      string
		wantRegion string
		wantModel  string
	}{
		{"eu-north-1/moonshotai.kimi-k2.5", "eu-north-1", "moonshotai.kimi-k2.5"},
		{"us-east-1/amazon.nova-lite-v1:0", "us-east-1", "amazon.nova-lite-v1:0"},
		{"ap-southeast-2/anthropic.claude-3-5-sonnet-20241022-v2:0", "ap-southeast-2", "anthropic.claude-3-5-sonnet-20241022-v2:0"},
		// GovCloud regions (multi-segment directional part)
		{"us-gov-east-1/amazon.nova-lite-v1:0", "us-gov-east-1", "amazon.nova-lite-v1:0"},
		{"us-gov-west-1/anthropic.claude-v2", "us-gov-west-1", "anthropic.claude-v2"},
		// Commitment-tier format: region is stripped, remainder (including slash) is the bare model ID
		{"eu-central-1/1-month-commitment/anthropic.claude-v1", "eu-central-1", "1-month-commitment/anthropic.claude-v1"},
		{"us-east-1/6-month-commitment/amazon.nova-lite-v1:0", "us-east-1", "6-month-commitment/amazon.nova-lite-v1:0"},
		// Model namespace prefix must be preserved as-is (not treated as a region)
		{"meta-llama/Llama-3.1-8B", "", "meta-llama/Llama-3.1-8B"},
		{"moonshotai.kimi-k2.5", "", "moonshotai.kimi-k2.5"},
		{"anthropic.claude-3-5-sonnet-20241022-v2:0", "", "anthropic.claude-3-5-sonnet-20241022-v2:0"},
		// Commitment strings alone must not match (start with digit)
		{"1-month-commitment/anthropic.claude-v1", "", "1-month-commitment/anthropic.claude-v1"},
		// ARN strings must not be split
		{"arn:aws:bedrock:us-east-1::foundation-model/amazon.nova-lite-v1:0", "", "arn:aws:bedrock:us-east-1::foundation-model/amazon.nova-lite-v1:0"},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			gotRegion, gotModel := parseBedrockRegionAndModel(tc.input)
			assert.Equal(t, tc.wantRegion, gotRegion)
			assert.Equal(t, tc.wantModel, gotModel)
		})
	}
}

func TestGetModelPathStripsRegion(t *testing.T) {
	provider := &BedrockProvider{}
	key := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{}}

	cases := []struct {
		model    string
		basePath string
		wantPath string
	}{
		{"eu-north-1/moonshotai.kimi-k2.5", "converse", "moonshotai.kimi-k2.5/converse"},
		{"us-east-1/amazon.nova-lite-v1:0", "converse", "amazon.nova-lite-v1:0/converse"},
		{"us-gov-east-1/amazon.nova-lite-v1:0", "converse", "amazon.nova-lite-v1:0/converse"},
		{"eu-central-1/1-month-commitment/anthropic.claude-v1", "converse", "1-month-commitment/anthropic.claude-v1/converse"},
		{"moonshotai.kimi-k2.5", "converse", "moonshotai.kimi-k2.5/converse"},
		{"meta-llama/Llama-3.1-8B", "converse", "meta-llama/Llama-3.1-8B/converse"},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			got, _ := provider.getModelPathAndRegion(nil, tc.basePath, tc.model, key)
			assert.Equal(t, tc.wantPath, got)
		})
	}
}

func TestGetModelPathStripsRegionWithARN(t *testing.T) {
	provider := &BedrockProvider{}
	arn := "arn:aws:bedrock:us-east-1::foundation-model"
	key := schemas.Key{
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			ARN: schemas.NewSecretVar(arn),
		},
	}

	cases := []struct {
		model    string
		wantPath string
	}{
		{
			// Region prefix must be stripped; only bareModel appears inside the ARN path.
			model:    "eu-north-1/anthropic.claude-v2",
			wantPath: url.PathEscape(arn+"/anthropic.claude-v2") + "/converse",
		},
		{
			// No region prefix — model used as-is inside the ARN path.
			model:    "anthropic.claude-v2",
			wantPath: url.PathEscape(arn+"/anthropic.claude-v2") + "/converse",
		},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			got, _ := provider.getModelPathAndRegion(nil, "converse", tc.model, key)
			assert.Equal(t, tc.wantPath, got)
		})
	}
}

// TestResolveBedrockRegion_AliasOverride verifies the per-alias Region
// override slots between the model-string prefix (highest priority) and the
// key-level Region (lower priority).
func TestResolveBedrockRegion_AliasOverride(t *testing.T) {
	keyRegion := "us-east-1"
	aliasRegion := "us-west-2"
	key := schemas.Key{
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Region: schemas.NewSecretVar(keyRegion),
		},
	}

	// Build ctx carrying an alias with Region override.
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID: "anthropic.claude-3-5-sonnet-20241022-v2:0",
			Region:  schemas.NewSecretVar(aliasRegion),
		},
	})

	// Bare model — alias.Region wins over key.Region.
	if got := resolveBedrockRegion(ctx, key, "anthropic.claude-3-5-sonnet-20241022-v2:0"); got != aliasRegion {
		t.Errorf("alias override should win over key region: got %q, want %q", got, aliasRegion)
	}

	// Model string with explicit region prefix — wins over alias override.
	if got := resolveBedrockRegion(ctx, key, "eu-west-1/anthropic.claude-v2"); got != "eu-west-1" {
		t.Errorf("model-string region should win over alias override: got %q", got)
	}

	// No alias in ctx — falls through to key.Region.
	emptyCtx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	if got := resolveBedrockRegion(emptyCtx, key, "anthropic.claude-v2"); got != keyRegion {
		t.Errorf("no alias: should use key.Region: got %q, want %q", got, keyRegion)
	}
}

// TestResolveBedrockARN_AliasOverride verifies the BedrockAliasCfg
// InferenceProfileARN override takes precedence over key.BedrockKeyConfig.ARN.
func TestResolveBedrockARN_AliasOverride(t *testing.T) {
	keyARN := "arn:aws:bedrock:us-east-1:1234567890:resource-config/default"
	aliasARN := "arn:aws:bedrock:us-east-1:1234567890:inference-profile/us.anthropic.claude-3-7-sonnet"
	key := schemas.Key{
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			ARN: schemas.NewSecretVar(keyARN),
		},
	}

	// No alias — falls back to key.ARN.
	if got := resolveBedrockARN(nil, key); got != keyARN {
		t.Errorf("nil ctx: got %q, want key ARN %q", got, keyARN)
	}

	// Alias with InferenceProfileARN override wins.
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID: "anthropic.claude-3-7-sonnet-20250219-v1:0",
			BedrockAliasCfg: &schemas.BedrockAliasCfg{
				InferenceProfileARN: schemas.NewSecretVar(aliasARN),
			},
		},
	})
	if got := resolveBedrockARN(ctx, key); got != aliasARN {
		t.Errorf("alias override should win: got %q, want %q", got, aliasARN)
	}

	// Empty alias ARN — falls through to key.ARN.
	ctx2 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx2.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "x",
		Config: &schemas.AliasConfig{
			ModelID: "x",
			BedrockAliasCfg: &schemas.BedrockAliasCfg{
				InferenceProfileARN: schemas.NewSecretVar(""),
			},
		},
	})
	if got := resolveBedrockARN(ctx2, key); got != keyARN {
		t.Errorf("empty alias ARN should fall through to key ARN: got %q, want %q", got, keyARN)
	}
}

func TestResolveBedrockRegion(t *testing.T) {
	configuredRegion := "ap-southeast-1"
	key := schemas.Key{
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Region: schemas.NewSecretVar(configuredRegion),
		},
	}
	keyNoRegion := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{}}

	cases := []struct {
		desc       string
		key        schemas.Key
		model      string
		wantRegion string
	}{
		{"model region overrides key config", key, "eu-north-1/moonshotai.kimi-k2.5", "eu-north-1"},
		{"key config used when no model region", key, "moonshotai.kimi-k2.5", configuredRegion},
		{"default used when neither configured", keyNoRegion, "moonshotai.kimi-k2.5", DefaultBedrockRegion},
		{"model region overrides even when key has region", key, "us-west-2/amazon.nova-lite-v1:0", "us-west-2"},
	}
	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			got := resolveBedrockRegion(nil, tc.key, tc.model)
			assert.Equal(t, tc.wantRegion, got)
		})
	}
}

// TestResolveBedrockRegion_StampsNonDefaultRegion verifies the resolved region
// is stamped on ctx (BifrostContextKeyBedrockRegion) when it is non-default or
// explicitly configured, and left unstamped only for the unconfigured default
// region — so the pricing path can resolve the same region the request actually
// went to without disturbing the existing bare-lookup behavior for
// default-region requests that have no explicit region source.
func TestResolveBedrockRegion_StampsNonDefaultRegion(t *testing.T) {
	keyRegion := "us-gov-west-1"
	key := schemas.Key{
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Region: schemas.NewSecretVar(keyRegion),
		},
	}

	// Non-default key region — stamps ctx.
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	got := resolveBedrockRegion(ctx, key, "anthropic.claude-3-5-sonnet-20241022-v2:0")
	assert.Equal(t, keyRegion, got)
	v, ok := ctx.Value(schemas.BifrostContextKeyBedrockRegion).(string)
	assert.True(t, ok, "ctx should be stamped with the non-default region")
	assert.Equal(t, keyRegion, v)

	// Default key region explicitly configured — stamped: the request was
	// made with an explicit region, so pricing must use the same regional row.
	defaultKey := schemas.Key{
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Region: schemas.NewSecretVar("us-east-1"),
		},
	}
	ctx2 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	got2 := resolveBedrockRegion(ctx2, defaultKey, "anthropic.claude-3-5-sonnet-20241022-v2:0")
	assert.Equal(t, "us-east-1", got2)
	v2, ok2 := ctx2.Value(schemas.BifrostContextKeyBedrockRegion).(string)
	assert.True(t, ok2, "ctx should be stamped for an explicitly configured default region")
	assert.Equal(t, "us-east-1", v2)

	// Unconfigured default region — ctx NOT stamped (bare lookup as before).
	unconfiguredKey := schemas.Key{
		BedrockKeyConfig: &schemas.BedrockKeyConfig{},
	}
	ctx2b := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	got2b := resolveBedrockRegion(ctx2b, unconfiguredKey, "anthropic.claude-3-5-sonnet-20241022-v2:0")
	assert.Equal(t, "us-east-1", got2b)
	_, ok2b := ctx2b.Value(schemas.BifrostContextKeyBedrockRegion).(string)
	assert.False(t, ok2b, "ctx should not be stamped for the unconfigured default region")

	// Model-string prefix wins — stamps the prefixed region.
	ctx3 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	got3 := resolveBedrockRegion(ctx3, key, "us-gov-east-1/amazon.nova-lite-v1:0")
	assert.Equal(t, "us-gov-east-1", got3)
	v3, ok3 := ctx3.Value(schemas.BifrostContextKeyBedrockRegion).(string)
	assert.True(t, ok3, "ctx should be stamped with the model-string region")
	assert.Equal(t, "us-gov-east-1", v3)

	// nil ctx — no panic, no stamp (best-effort).
	assert.Equal(t, "us-gov-west-1", resolveBedrockRegion(nil, key, "anthropic.claude-3-5-sonnet-20241022-v2:0"))
}

func TestResolveBedrockRegion_ClearsStaleStampForDefaultRegion(t *testing.T) {
	key := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{}}
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyBedrockRegion, "us-gov-west-1")

	got := resolveBedrockRegion(ctx, key, "anthropic.claude-3-5-sonnet-20241022-v2:0")
	assert.Equal(t, "us-east-1", got)
	_, ok := ctx.Value(schemas.BifrostContextKeyBedrockRegion).(string)
	assert.False(t, ok, "default region must clear a stale stamp so a non-default run cannot leak into a later default-region one")
}

// TestInvokeURL_StampsGovCloudRegionOnContext verifies that a bare model
// resolved through invokeURL stamps the resolved GovCloud region onto the
// request context, so the pricing path (LookupScopes.Region) sees the same
// region the request went to.
func TestInvokeURL_StampsGovCloudRegionOnContext(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	provider := &BedrockProvider{}
	key := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{Region: schemas.NewSecretVar("us-gov-west-1")}}

	url, region := provider.invokeURL(ctx, key, "anthropic.claude-sonnet-4-5", bedrockInvokeAction)
	require.Equal(t, "us-gov-west-1", region)
	require.Contains(t, url, "bedrock-runtime.us-gov-west-1.amazonaws.com")
	require.Equal(t, "us-gov-west-1", ctx.Value(schemas.BifrostContextKeyBedrockRegion).(string))
}

// TestMakeStreamingRequest_StampsGovCloudRegionOnContext verifies that the
// Converse-stream path (makeStreamingRequest) stamps the resolved GovCloud
// region onto the request context for a fresh bare-model request.
func TestMakeStreamingRequest_StampsGovCloudRegionOnContext(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	provider := newTestProviderWithServer(t, ts)
	ctx := testBedrockCtx()
	key := schemas.Key{
		Value: *schemas.NewSecretVar("test-api-key"),
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Region: schemas.NewSecretVar("us-gov-west-1"),
		},
	}

	// The HTTP call will return garbage and fail; the stamp happens before
	// the request, so the test only checks the ctx side effect.
	_, _ = provider.makeStreamingRequest(ctx, []byte(`{}`), key, "anthropic.claude-sonnet-4-5", "converse-stream")
	require.Equal(t, "us-gov-west-1", ctx.Value(schemas.BifrostContextKeyBedrockRegion).(string))
}

// TestCompleteAgentRuntimeRequestRegionStamping verifies the Agent Runtime
// request stamps the region the call actually addressed: the alias-level
// region wins over the key config, an explicitly configured default region
// is still stamped, and an unconfigured default region is not stamped (a
// stale stamp is cleared) so the pricing path falls back to the bare lookup.
func TestCompleteAgentRuntimeRequestRegionStamping(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	provider := newTestProviderWithServer(t, ts)

	key := schemas.Key{
		Value: *schemas.NewSecretVar("test-api-key"),
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Region: schemas.NewSecretVar("us-east-1"),
		},
	}

	// Alias region wins over key config.
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "best-claude",
		Config: &schemas.AliasConfig{
			ModelID: "amazon.nova-lite-v1:0",
			Region:  schemas.NewSecretVar("eu-west-1"),
		},
	})
	_, _, _, _ = provider.completeAgentRuntimeRequest(ctx, []byte(`{}`), "/rerank", key)
	if got := ctx.Value(schemas.BifrostContextKeyBedrockRegion); got != "eu-west-1" {
		t.Errorf("alias region should win over key config: got %v, want %q", got, "eu-west-1")
	}

	// Key config only (no alias): key region is stamped.
	ctx2 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	_, _, _, _ = provider.completeAgentRuntimeRequest(ctx2, []byte(`{}`), "/rerank", key)
	if got := ctx2.Value(schemas.BifrostContextKeyBedrockRegion); got != "us-east-1" {
		t.Errorf("key region should be stamped: got %v, want %q", got, "us-east-1")
	}

	// Unconfigured default: stale stamp cleared so the pricing path keeps the bare lookup.
	ctx3 := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	ctx3.SetValue(schemas.BifrostContextKeyBedrockRegion, "eu-west-1")
	_, _, _, _ = provider.completeAgentRuntimeRequest(ctx3, []byte(`{}`), "/rerank", schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{}})
	if got := ctx3.Value(schemas.BifrostContextKeyBedrockRegion); got != nil {
		t.Errorf("default region should clear stale stamp: got %v, want nil", got)
	}
}

// TestInvokeURL_NonGovCloudRegionStampsOnContext is a provider-harness
// regression through the real request path: a non-default, non-GovCloud
// region (e.g. eu-west-1) is stamped on the request context so the pricing
// path resolves the same region the request went to. The change is not
// GovCloud-specific.
func TestInvokeURL_NonGovCloudRegionStampsOnContext(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	provider := &BedrockProvider{}
	key := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{Region: schemas.NewSecretVar("eu-west-1")}}

	url, region := provider.invokeURL(ctx, key, "anthropic.claude-sonnet-4-5", bedrockInvokeAction)
	require.Equal(t, "eu-west-1", region)
	require.Contains(t, url, "bedrock-runtime.eu-west-1.amazonaws.com")
	require.Equal(t, "eu-west-1", ctx.Value(schemas.BifrostContextKeyBedrockRegion).(string))
}
