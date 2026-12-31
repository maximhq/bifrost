package configstore

import (
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGenerateKeyHash_LegacyAliasesPreserveByteShape proves that an
// unenriched alias (only ModelID set) marshals into the hasher as the legacy
// {"k":"v"} string-valued shape, which is what keeps config_hash byte-stable
// across the refactor. If MarshalJSON ever stops emitting the legacy form for
// ModelID-only entries, this test fires.
//
// Strategy: hash the same Key with two equivalent alias representations — the
// rich KeyAliases{"k": {ModelID: "v"}} and (a hand-rolled JSON for) the
// legacy "k": "v" shape — and confirm both feed identical bytes into the
// hasher by checking that the marshaled outputs match. We don't recompute the
// full SHA256 since GenerateKeyHash composes many field bytes; the marshaling
// stability of the alias map alone is the regression-prone surface.
func TestGenerateKeyHash_LegacyAliasesPreserveByteShape(t *testing.T) {
	key := schemas.Key{
		Name:    "openai-key",
		Value:   *schemas.NewSecretVar("sk-test"),
		Weight:  1.0,
		Aliases: schemas.KeyAliases{"best-model": {ModelID: "gpt-4o-deployment"}},
	}

	gotMarshal, err := sonic.Marshal(key.Aliases)
	require.NoError(t, err)
	assert.Equal(t,
		`{"best-model":"gpt-4o-deployment"}`,
		string(gotMarshal),
		"unenriched alias should marshal to the legacy string-valued wire shape; otherwise GenerateKeyHash drifts from pre-refactor rows",
	)

	// And GenerateKeyHash itself runs cleanly with the new types.
	hash, err := GenerateKeyHash(key)
	require.NoError(t, err)
	assert.NotEmpty(t, hash)
}

// TestGenerateKeyHash_RichAliasesProduceDifferentHash sanity-checks the other
// side: enriching an alias with ModelName/Family/etc. *does* change the hash,
// so genuine config changes are still detected.
func TestGenerateKeyHash_RichAliasesProduceDifferentHash(t *testing.T) {
	canonical := "gpt-4o"
	family := schemas.ModelFamilyOpenAI

	legacy := schemas.Key{
		Name:    "k",
		Value:   *schemas.NewSecretVar("sk"),
		Weight:  1.0,
		Aliases: schemas.KeyAliases{"x": {ModelID: "y"}},
	}
	rich := schemas.Key{
		Name:   "k",
		Value:  *schemas.NewSecretVar("sk"),
		Weight: 1.0,
		Aliases: schemas.KeyAliases{"x": {
			ModelID:     "y",
			ModelName:   &canonical,
			ModelFamily: &family,
		}},
	}

	legacyHash, err := GenerateKeyHash(legacy)
	require.NoError(t, err)
	richHash, err := GenerateKeyHash(rich)
	require.NoError(t, err)

	assert.NotEqual(t, legacyHash, richHash, "enriching an alias must change the key hash so config diffs are detected")
}

// TestGenerateKeyHash_ServiceTier pins that a key or alias service_tier changes the key hash, so a
// config.json edit is detected, while a key without one keeps its existing hash.
func TestGenerateKeyHash_ServiceTier(t *testing.T) {
	priority := schemas.BifrostServiceTierPriority
	flex := schemas.BifrostServiceTierFlex
	base := schemas.Key{Name: "k", Value: *schemas.NewSecretVar("sk"), Weight: 1.0, Aliases: schemas.KeyAliases{"x": {ModelID: "y"}}}

	baseHash, err := GenerateKeyHash(base)
	require.NoError(t, err)

	keyTier := base
	keyTier.ServiceTier = &priority
	keyTierHash, err := GenerateKeyHash(keyTier)
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, keyTierHash, "a key service_tier must change the hash")

	keyTier.ServiceTier = &flex
	flexHash, err := GenerateKeyHash(keyTier)
	require.NoError(t, err)
	assert.NotEqual(t, keyTierHash, flexHash, "changing the key service_tier must change the hash")

	aliasTier := base
	aliasTier.Aliases = schemas.KeyAliases{"x": {ModelID: "y", ServiceTier: &flex}}
	aliasMarshal, err := sonic.Marshal(aliasTier.Aliases)
	require.NoError(t, err)
	assert.Equal(t, `{"x":{"model_id":"y","service_tier":"flex"}}`, string(aliasMarshal), "an alias carrying only a tier must not collapse to the legacy string shape")
	aliasTierHash, err := GenerateKeyHash(aliasTier)
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, aliasTierHash, "an alias service_tier must change the hash")
}

// TestGenerateKeyHash_ForceFixedBudgetThinking pins that an alias
// force_fixed_budget_thinking changes the key hash, true and false hash apart,
// and an alias without it keeps its existing hash.
func TestGenerateKeyHash_ForceFixedBudgetThinking(t *testing.T) {
	keyWith := func(force *bool) schemas.Key {
		return schemas.Key{Name: "k", Value: *schemas.NewSecretVar("sk"), Weight: 1.0, Aliases: schemas.KeyAliases{"x": {ModelID: "y", ForceFixedBudgetThinking: force}}}
	}
	legacy := schemas.Key{Name: "k", Value: *schemas.NewSecretVar("sk"), Weight: 1.0, Aliases: schemas.KeyAliases{"x": {ModelID: "y"}}}

	// The hash this key had before force_fixed_budget_thinking existed, taken from dev
	// without the field. An alias that leaves it unset must keep it, or an upgrade would
	// read every stored key with an alias as edited in config.json.
	const hashBeforeForceFixedBudgetThinking = "2501b20f49612477c48060d016ec02059a96e8282e44ede7a3e94941c8609c42"
	legacyHash, err := GenerateKeyHash(legacy)
	require.NoError(t, err)
	assert.Equal(t, hashBeforeForceFixedBudgetThinking, legacyHash, "an alias without force_fixed_budget_thinking must keep the hash it had before the field existed")
	unsetHash, err := GenerateKeyHash(keyWith(nil))
	require.NoError(t, err)
	assert.Equal(t, hashBeforeForceFixedBudgetThinking, unsetHash, "an unset force_fixed_budget_thinking must keep the existing hash")

	trueHash, err := GenerateKeyHash(keyWith(schemas.Ptr(true)))
	require.NoError(t, err)
	assert.NotEqual(t, unsetHash, trueHash, "force_fixed_budget_thinking true must change the hash")

	falseHash, err := GenerateKeyHash(keyWith(schemas.Ptr(false)))
	require.NoError(t, err)
	assert.NotEqual(t, unsetHash, falseHash, "force_fixed_budget_thinking false must change the hash")
	assert.NotEqual(t, trueHash, falseHash, "true and false must hash apart")
}

// TestGenerateKeyHash_VertexBatchGCSConfig pins that a Vertex key's bucket list changes the key
// hash, so a config.json edit to the list is detected, while a key without one keeps its hash.
func TestGenerateKeyHash_VertexBatchGCSConfig(t *testing.T) {
	newKey := func(buckets ...schemas.GCSBucketConfig) schemas.Key {
		key := schemas.Key{Name: "k", Value: *schemas.NewSecretVar(""), Weight: 1.0, VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar("my-gcp-project"),
			Region:    *schemas.NewSecretVar("us-central1"),
		}}
		if len(buckets) > 0 {
			key.VertexKeyConfig.BatchGCSConfig = &schemas.BatchGCSConfig{Buckets: buckets}
		}
		return key
	}
	hashOf := func(key schemas.Key) string {
		t.Helper()
		hash, err := GenerateKeyHash(key)
		require.NoError(t, err)
		return hash
	}

	// The hash this key had before a bucket list could be set, taken from the code as it was
	// then. A key that has no list must keep it, or an upgrade would read every stored Vertex
	// key as edited in config.json.
	const hashBeforeBucketLists = "798e7b76768f6f44e02575a83b65e6cd233574b19e08558b1a05b74110d0e851"
	baseHash := hashOf(newKey())
	assert.Equal(t, hashBeforeBucketLists, baseHash, "a key without a bucket list must keep the hash it had before the list existed")
	assert.Equal(t, baseHash, hashOf(newKey()), "a key without a bucket list must hash the same every time")

	listedHash := hashOf(newKey(schemas.GCSBucketConfig{BucketName: "team-files"}))
	assert.NotEqual(t, baseHash, listedHash, "adding a bucket list must change the hash")
	assert.NotEqual(t, listedHash, hashOf(newKey(schemas.GCSBucketConfig{BucketName: "team-batch"})), "changing a bucket name must change the hash")
	assert.NotEqual(t, listedHash, hashOf(newKey(schemas.GCSBucketConfig{BucketName: "team-files", Prefix: "jobs/"})), "changing a prefix must change the hash")
}

// allow_any_bucket changes which buckets a Bedrock key serves, so flipping it in config.json is an
// edit: the key hash must change and the redacted key the API returns must keep the flag.
func TestGenerateKeyHash_BedrockAllowAnyBucket(t *testing.T) {
	build := func(batch string) schemas.Key {
		var cfg schemas.BatchS3Config
		require.NoError(t, sonic.Unmarshal([]byte(batch), &cfg))
		return schemas.Key{Name: "bedrock", Weight: 1, BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIAIOSFODNN7EXAMPLE"), SecretKey: *schemas.NewSecretVar("secret"),
			Region: schemas.NewSecretVar("us-east-1"), BatchS3Config: &cfg,
		}}
	}
	off, err := GenerateKeyHash(build(`{"allow_any_bucket":false}`))
	require.NoError(t, err)
	on, err := GenerateKeyHash(build(`{"allow_any_bucket":true}`))
	require.NoError(t, err)
	assert.NotEqual(t, off, on, "turning allow_any_bucket on left the key hash unchanged, so a config.json edit would be ignored")

	// An unchanged key keeps its hash: the field's absence and false hash alike.
	absent, err := GenerateKeyHash(build(`{}`))
	require.NoError(t, err)
	assert.Equal(t, off, absent, "allow_any_bucket=false must hash like a key that never set it")

	redacted := RedactedKey(build(`{"allow_any_bucket":true}`))
	require.NotNil(t, redacted.BedrockKeyConfig)
	require.NotNil(t, redacted.BedrockKeyConfig.BatchS3Config)
	data, err := sonic.Marshal(redacted.BedrockKeyConfig.BatchS3Config)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"allow_any_bucket":true`, "the redacted key dropped allow_any_bucket")
}

// TestGenerateKeyHash_BedrockKeyHashUnchangedOnUpgrade pins the hashes a Bedrock key that never sets
// allow_any_bucket had before the field existed. Boot compares the stored config_hash with the hash
// of config.json's key, so a hash that moved on upgrade would rewrite every Bedrock key on the first
// boot of the new version. The golden values were computed by the release without the field.
func TestGenerateKeyHash_BedrockKeyHashUnchangedOnUpgrade(t *testing.T) {
	build := func(batch *schemas.BatchS3Config) schemas.Key {
		return schemas.Key{ID: "k1", Name: "bedrock", Weight: 1, Models: []string{"*"}, BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIAIOSFODNN7EXAMPLE"), SecretKey: *schemas.NewSecretVar("secret"),
			Region: schemas.NewSecretVar("us-east-1"), BatchS3Config: batch,
		}}
	}
	cases := []struct {
		name  string
		batch *schemas.BatchS3Config
		want  string
	}{
		{"no batch_s3_config", nil, "9d9d02b1676539d0860c82e505368f74e36d7a2886ac3d9898daae8f5097007c"},
		{"empty batch_s3_config", &schemas.BatchS3Config{}, "48afa2aba866ca417fa3830fa0e42698b1e4dc587fa190b8fb556b2e052d7b57"},
		{"listed bucket", &schemas.BatchS3Config{Buckets: []schemas.S3BucketConfig{{BucketName: "team-batch", Prefix: "jobs/", IsDefault: true}}}, "a8363ec29372379eb9f075c5010ae19ba579925837db96905becb6894b7bebfc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := GenerateKeyHash(build(tc.batch))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got, "the hash of a Bedrock key that does not set allow_any_bucket changed")
		})
	}
}

func TestGenerateKeyHash_CoreWeaveForgeKeyConfig(t *testing.T) {
	base := schemas.Key{ID: "k1", Name: "cw-key", Value: *schemas.NewSecretVar("sk-cw")}
	baseHash, err := GenerateKeyHash(base)
	require.NoError(t, err)

	emptyCfg := base
	emptyCfg.CoreWeaveForgeKeyConfig = &schemas.CoreWeaveForgeKeyConfig{}
	emptyHash, err := GenerateKeyHash(emptyCfg)
	require.NoError(t, err)
	assert.Equal(t, baseHash, emptyHash, "empty project config must hash identically to nil")

	projA := base
	projA.CoreWeaveForgeKeyConfig = &schemas.CoreWeaveForgeKeyConfig{Project: "team-a/proj-1"}
	hashA, err := GenerateKeyHash(projA)
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, hashA, "setting project must change the key hash")

	projB := base
	projB.CoreWeaveForgeKeyConfig = &schemas.CoreWeaveForgeKeyConfig{Project: "team-a/proj-2"}
	hashB, err := GenerateKeyHash(projB)
	require.NoError(t, err)
	assert.NotEqual(t, hashA, hashB, "changing project must change the key hash")
}
