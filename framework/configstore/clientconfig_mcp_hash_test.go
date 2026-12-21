package configstore

import (
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGenerateMCPClientHash_NeedsSessionStickiness_NilVsFalseVsTrue pins the
// three-way distinction the config.json reconciliation-mismatch fix depends
// on:
//
//   - nil must hash identically to how the field hashed before it existed at
//     all (zero contribution) — this is what lets a pre-existing config.json
//     entry that still omits the field coincidentally match a migration-era
//     stale DB hash, so the migration's true backfill isn't clobbered by a
//     forced resync on the next restart.
//   - true and false must each hash distinctly from nil AND from each other —
//     an admin's explicit `needs_session_stickiness: false` in config.json
//     must drift the hash so the mismatch is actually detected, instead of
//     silently colliding with a stale hash and never taking effect.
func TestGenerateMCPClientHash_NeedsSessionStickiness_NilVsFalseVsTrue(t *testing.T) {
	base := func(stickiness *bool) tables.TableMCPClient {
		return tables.TableMCPClient{
			Name:                   "client",
			ConnectionType:         "http",
			AuthType:               "headers",
			NeedsSessionStickiness: stickiness,
		}
	}
	truePtr := true
	falsePtr := false

	nilHash, err := GenerateMCPClientHash(base(nil))
	require.NoError(t, err)
	trueHash, err := GenerateMCPClientHash(base(&truePtr))
	require.NoError(t, err)
	falseHash, err := GenerateMCPClientHash(base(&falsePtr))
	require.NoError(t, err)

	assert.NotEqual(t, nilHash, trueHash, "true must hash differently from nil")
	assert.NotEqual(t, nilHash, falseHash, "false must hash differently from nil — otherwise a genuine config.json edit to false is silently ignored")
	assert.NotEqual(t, trueHash, falseHash, "true and false must hash differently from each other")
}

// TestGenerateMCPClientHash_EndpointSlug: an omitted slug leaves the hash exactly as before the field was
// hashed (no mass re-sync of stored clients), a declared one drifts it, and spellings that normalise
// to the same slug hash the same.
func TestGenerateMCPClientHash_EndpointSlug(t *testing.T) {
	base := func(slug string) tables.TableMCPClient {
		return tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", EndpointSlug: slug}
	}
	hash := func(slug string) string {
		h, err := GenerateMCPClientHash(base(slug))
		require.NoError(t, err)
		return h
	}

	assert.Equal(t, "4e079178fdf0b46b348e3f1b415589e6bd519a73a280faf9200ad204ad389edf", hash(""),
		"an omitted slug must not move existing stored hashes")
	assert.NotEqual(t, hash(""), hash("custom"), "declaring a slug must drift the hash")
	assert.NotEqual(t, hash("custom"), hash("other"), "changing a declared slug must drift the hash")
	assert.Equal(t, hash("my-slug"), hash("My Slug"), "spellings of the same slug must hash the same")
}

// TestGenerateMCPClientHash_ToolSyncIntervalAndExecutionTimeout: 0 (use the global setting) leaves
// the hash exactly as before these fields were hashed (no mass re-sync of stored clients), and a
// declared or changed value drifts it, so an edit to only these fields in config.json is synced.
func TestGenerateMCPClientHash_ToolSyncIntervalAndExecutionTimeout(t *testing.T) {
	hash := func(syncIntervalSeconds, executionTimeoutSeconds int) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{
			Name:                 "client",
			ConnectionType:       "http",
			AuthType:             "headers",
			ToolSyncInterval:     syncIntervalSeconds,
			ToolExecutionTimeout: executionTimeoutSeconds,
		})
		require.NoError(t, err)
		return h
	}

	assert.Equal(t, "4e079178fdf0b46b348e3f1b415589e6bd519a73a280faf9200ad204ad389edf", hash(0, 0),
		"unset values must not move existing stored hashes")
	assert.NotEqual(t, hash(0, 0), hash(60, 0), "declaring tool_sync_interval must drift the hash")
	assert.NotEqual(t, hash(60, 0), hash(120, 0), "changing tool_sync_interval must drift the hash")
	assert.NotEqual(t, hash(0, 0), hash(0, 30), "declaring tool_execution_timeout must drift the hash")
	assert.NotEqual(t, hash(0, 30), hash(0, 45), "changing tool_execution_timeout must drift the hash")
	assert.NotEqual(t, hash(60, 0), hash(0, 60), "the two fields must not hash the same")
}

// TestGenerateMCPClientHash_ClientCredentials: a declared or edited
// client_credentials block drifts the hash, so a config.json edit reconciles.
func TestGenerateMCPClientHash_ClientCredentials(t *testing.T) {
	hash := func(cc *schemas.MCPClientCredentialsConfig) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "client_credentials", ClientCredentials: cc})
		require.NoError(t, err)
		return h
	}
	cc := func(secret string) *schemas.MCPClientCredentialsConfig {
		return &schemas.MCPClientCredentialsConfig{ClientID: schemas.NewSecretVar("bifrost"), ClientSecret: schemas.NewSecretVar(secret)}
	}
	assert.NotEqual(t, hash(nil), hash(cc("a")), "declaring the block must drift the hash")
	assert.NotEqual(t, hash(cc("a")), hash(cc("b")), "a rotated secret must drift the hash")
	assert.Equal(t, hash(cc("a")), hash(cc("a")))
}

// TestGenerateMCPClientHash_AWSSigV4: a declared or edited aws_sigv4 block drifts
// the hash, so a config.json edit reconciles.
func TestGenerateMCPClientHash_AWSSigV4(t *testing.T) {
	hash := func(cfg *schemas.MCPAWSSigV4Config) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "aws_sigv4", AWSSigV4: cfg})
		require.NoError(t, err)
		return h
	}
	sigv4 := func(region, role string) *schemas.MCPAWSSigV4Config {
		cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(region)}
		if role != "" {
			cfg.RoleARN = schemas.NewSecretVar(role)
		}
		return cfg
	}
	assert.NotEqual(t, hash(nil), hash(sigv4("us-east-1", "")), "declaring the block must drift the hash")
	assert.NotEqual(t, hash(sigv4("us-east-1", "")), hash(sigv4("us-west-2", "")), "a new region must drift the hash")
	assert.NotEqual(t, hash(sigv4("us-east-1", "")), hash(sigv4("us-east-1", "arn:aws:iam::123456789012:role/r")), "a new role must drift the hash")
	assert.Equal(t, hash(sigv4("us-east-1", "")), hash(sigv4("us-east-1", "")))
}

// TestGenerateKeyHash_OAuthKeyConfigIsOrderIndependent pins that an unchanged OAuth key hashes
// the same on every call. extra_params is a map; an encoder that walks it in iteration order
// makes the hash differ between restarts, and reconcileProviderKeys then treats the stored key
// as edited in config.json and replaces it, undoing dashboard edits.
func TestGenerateKeyHash_OAuthKeyConfigIsOrderIndependent(t *testing.T) {
	build := func(order []string) schemas.Key {
		params := map[string]string{}
		for _, k := range order {
			params[k] = "v-" + k
		}
		return schemas.Key{
			ID:   "k1",
			Name: "oauth",
			OAuthKeyConfig: &schemas.OAuthKeyConfig{
				GrantType:    schemas.OAuthGrantClientCredentials,
				TokenURL:     *schemas.NewSecretVar("https://idp.example/oauth2/token"),
				ClientID:     schemas.NewSecretVar("id"),
				ClientSecret: schemas.NewSecretVar("secret"),
				ExtraParams:  params,
			},
		}
	}
	want, err := GenerateKeyHash(build([]string{"a", "b", "c", "d", "e"}))
	require.NoError(t, err)
	for i := 0; i < 40; i++ {
		got, err := GenerateKeyHash(build([]string{"e", "d", "c", "b", "a"}))
		require.NoError(t, err)
		require.Equal(t, want, got, "iteration %d: the hash must not depend on map iteration order", i)
	}
}

// TestGenerateKeyHash_OAuthSecretsHashByReference pins that rotating the environment value
// behind an env-backed OAuth secret does not change the key's hash. The file itself is
// unchanged, so reconciliation must keep the stored key and its dashboard edits, exactly as
// it does for an env-backed top-level value. A changed literal is still an edit.
func TestGenerateKeyHash_OAuthSecretsHashByReference(t *testing.T) {
	build := func(secret, tokenURL string) schemas.Key {
		return schemas.Key{ID: "k1", Name: "oauth", OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType:    schemas.OAuthGrantClientCredentials,
			TokenURL:     *schemas.NewSecretVar(tokenURL),
			ClientID:     schemas.NewSecretVar("env.HASH_TEST_OAUTH_CLIENT_ID"),
			ClientSecret: schemas.NewSecretVar(secret),
		}}
	}
	t.Setenv("HASH_TEST_OAUTH_CLIENT_ID", "client-v1")
	t.Setenv("HASH_TEST_OAUTH_SECRET", "secret-v1")
	t.Setenv("HASH_TEST_OAUTH_TOKEN_URL", "https://idp-v1.example/token")
	before, err := GenerateKeyHash(build("env.HASH_TEST_OAUTH_SECRET", "env.HASH_TEST_OAUTH_TOKEN_URL"))
	require.NoError(t, err)

	t.Setenv("HASH_TEST_OAUTH_CLIENT_ID", "client-v2")
	t.Setenv("HASH_TEST_OAUTH_SECRET", "secret-v2")
	t.Setenv("HASH_TEST_OAUTH_TOKEN_URL", "https://idp-v2.example/token")
	after, err := GenerateKeyHash(build("env.HASH_TEST_OAUTH_SECRET", "env.HASH_TEST_OAUTH_TOKEN_URL"))
	require.NoError(t, err)
	require.Equal(t, before, after, "rotating env-backed OAuth secrets changed the hash of an unchanged file")

	literalA, err := GenerateKeyHash(build("literal-a", "https://idp.example/token"))
	require.NoError(t, err)
	literalB, err := GenerateKeyHash(build("literal-b", "https://idp.example/token"))
	require.NoError(t, err)
	require.NotEqual(t, literalA, literalB, "a changed literal secret must still change the hash")

	viaRef, err := GenerateKeyHash(build("env.HASH_TEST_OAUTH_SECRET", "https://idp.example/token"))
	require.NoError(t, err)
	viaLiteral, err := GenerateKeyHash(build("secret-v2", "https://idp.example/token"))
	require.NoError(t, err)
	require.NotEqual(t, viaRef, viaLiteral, "switching between a reference and a literal is an edit")
}

// TestGenerateKeyHash_AnthropicWorkloadIdentityHashesByReference pins that a rotated env-backed
// identity token, which short-lived OIDC tokens always are, leaves an unchanged config.json key's
// hash alone, while a real edit to the block still moves it.
func TestGenerateKeyHash_AnthropicWorkloadIdentityHashesByReference(t *testing.T) {
	build := func(token, workspace string) schemas.Key {
		wif := &schemas.AnthropicWorkloadIdentityConfig{
			FederationRuleID: *schemas.NewSecretVar("fdrl_01abc"),
			OrganizationID:   *schemas.NewSecretVar("org-uuid"),
			ServiceAccountID: *schemas.NewSecretVar("svac_01def"),
			IdentitySource:   &schemas.IdentitySource{Type: schemas.IdentitySourceInline, Token: schemas.NewSecretVar(token)},
		}
		if workspace != "" {
			wif.WorkspaceID = schemas.NewSecretVar(workspace)
		}
		return schemas.Key{ID: "k1", Name: "anthropic-wif", AnthropicKeyConfig: &schemas.AnthropicKeyConfig{WorkloadIdentity: wif}}
	}
	t.Setenv("HASH_TEST_ANTHROPIC_IDENTITY_TOKEN", "jwt-v1")
	before, err := GenerateKeyHash(build("env.HASH_TEST_ANTHROPIC_IDENTITY_TOKEN", ""))
	require.NoError(t, err)
	t.Setenv("HASH_TEST_ANTHROPIC_IDENTITY_TOKEN", "jwt-v2")
	after, err := GenerateKeyHash(build("env.HASH_TEST_ANTHROPIC_IDENTITY_TOKEN", ""))
	require.NoError(t, err)
	require.Equal(t, before, after, "rotating the env-backed identity token changed the hash of an unchanged file")

	withWorkspace, err := GenerateKeyHash(build("env.HASH_TEST_ANTHROPIC_IDENTITY_TOKEN", "wrkspc_01ghi"))
	require.NoError(t, err)
	require.NotEqual(t, before, withWorkspace, "adding a workspace is an edit")

	literal, err := GenerateKeyHash(build("jwt-v2", ""))
	require.NoError(t, err)
	require.NotEqual(t, after, literal, "switching between a reference and a literal is an edit")

	plain, err := GenerateKeyHash(schemas.Key{ID: "k1", Name: "anthropic-wif"})
	require.NoError(t, err)
	require.NotEqual(t, plain, before, "adding the block is an edit")
}

// TestGenerateKeyHash_BedrockProfileHashesByReference pins that rotating the environment value
// behind an env-backed Bedrock profile does not change the key's hash. The file itself is
// unchanged, so reconciliation must keep the stored key and its dashboard edits, exactly as it
// does for an env-backed top-level value. A changed literal is still an edit.
func TestGenerateKeyHash_BedrockProfileHashesByReference(t *testing.T) {
	build := func(profile string) schemas.Key {
		return schemas.Key{ID: "k1", Name: "bedrock-profile", BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Profile: schemas.NewSecretVar(profile),
			Region:  schemas.NewSecretVar("us-east-1"),
		}}
	}
	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v1")
	before, err := GenerateKeyHash(build("env.HASH_TEST_BEDROCK_PROFILE"))
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(before, BedrockProfileSourceHashMarker), "secret-backed profile hashes must carry the source marker")
	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v2")
	after, err := GenerateKeyHash(build("env.HASH_TEST_BEDROCK_PROFILE"))
	require.NoError(t, err)
	require.Equal(t, before, after, "rotating the env-backed Bedrock profile changed the hash of an unchanged file")

	literalA, err := GenerateKeyHash(build("team-a"))
	require.NoError(t, err)
	literalB, err := GenerateKeyHash(build("team-b"))
	require.NoError(t, err)
	require.NotEqual(t, literalA, literalB, "a changed literal profile must still change the hash")

	viaRef, err := GenerateKeyHash(build("env.HASH_TEST_BEDROCK_PROFILE"))
	require.NoError(t, err)
	require.NotEqual(t, viaRef, literalB, "switching between a reference and a literal is an edit")
}

// TestKeyHashMatchesLegacyBedrockProfile pins the upgrade path for keys hashed before the
// Bedrock profile was hashed by source: the old resolved-value hash is recognised as this
// unchanged key, while another key's hash and a real edit are not.
func TestKeyHashMatchesLegacyBedrockProfile(t *testing.T) {
	build := func(profile, region string) schemas.Key {
		return schemas.Key{ID: "k1", Name: "bedrock-profile", BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Profile: schemas.NewSecretVar(profile),
			Region:  schemas.NewSecretVar(region),
		}}
	}
	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v1")
	key := build("env.HASH_TEST_BEDROCK_PROFILE", "us-east-1")
	current, err := GenerateKeyHash(key)
	require.NoError(t, err)
	legacy, err := LegacyBedrockProfileKeyHash(key)
	require.NoError(t, err)
	require.NotEqual(t, current, legacy)

	ok, err := KeyHashMatchesLegacyBedrockProfile(key, legacy)
	require.NoError(t, err)
	require.True(t, ok, "the resolved-profile hash of an unchanged key must be recognised")

	editedLegacy, err := LegacyBedrockProfileKeyHash(build("env.HASH_TEST_BEDROCK_PROFILE", "us-west-2"))
	require.NoError(t, err)
	ok, err = KeyHashMatchesLegacyBedrockProfile(key, editedLegacy)
	require.NoError(t, err)
	require.False(t, ok, "a real edit must still be detected")

	ok, err = KeyHashMatchesLegacyBedrockProfile(schemas.Key{ID: "k1", Name: "no-profile"}, legacy)
	require.NoError(t, err)
	require.False(t, ok, "a key without a profile has no legacy profile hash")

	ok, err = KeyHashMatchesLegacyBedrockProfile(key, "not-a-hash")
	require.NoError(t, err)
	require.False(t, ok)
}

// TestKeyHashMatchesLegacyBedrockProfileSource pins that the unmarked source-based hash from
// the first revision of the profile hashing fix is recognised and upgraded.
func TestKeyHashMatchesLegacyBedrockProfileSource(t *testing.T) {
	build := func(profile string) schemas.Key {
		return schemas.Key{ID: "k1", Name: "bedrock-profile", BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Profile: schemas.NewSecretVar(profile),
			Region:  schemas.NewSecretVar("us-east-1"),
		}}
	}
	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v1")
	key := build("env.HASH_TEST_BEDROCK_PROFILE")
	sourceLegacy, err := LegacyBedrockProfileSourceKeyHash(key)
	require.NoError(t, err)
	current, err := GenerateKeyHash(key)
	require.NoError(t, err)
	require.NotEqual(t, current, sourceLegacy)

	ok, err := KeyHashMatchesLegacyBedrockProfileSource(key, sourceLegacy)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = KeyHashMatchesLegacyBedrockProfileSource(key, current)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = KeyHashMatchesLegacyBedrockProfileSource(schemas.Key{ID: "k1", Name: "no-profile"}, sourceLegacy)
	require.NoError(t, err)
	require.False(t, ok)
}

// TestKeyHashLegacyBedrockProfileAmbiguous pins when an unmarked legacy hash cannot be
// verified: an env-backed profile value rotated before source-based hashing deployed. A stored
// key that still reproduces the legacy hash is a real file edit, adding a profile to a key with
// no profile is a file edit, and marked or literal-profile hashes are always verifiable.
func TestKeyHashLegacyBedrockProfileAmbiguous(t *testing.T) {
	build := func(profile, region string, weight float64) schemas.Key {
		return schemas.Key{ID: "k1", Name: "bedrock-profile", Weight: weight, BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Profile: schemas.NewSecretVar(profile),
			Region:  schemas.NewSecretVar(region),
		}}
	}
	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v1")
	oldKey := build("env.HASH_TEST_BEDROCK_PROFILE", "us-east-1", 1)
	legacy, err := LegacyBedrockProfileKeyHash(oldKey)
	require.NoError(t, err)

	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v2")
	fileKey := build("env.HASH_TEST_BEDROCK_PROFILE", "us-east-1", 1)
	dbKey := build("env.HASH_TEST_BEDROCK_PROFILE", "us-east-1", 0.25)
	ambiguous, err := KeyHashLegacyBedrockProfileAmbiguous(fileKey, dbKey, legacy)
	require.NoError(t, err)
	require.True(t, ambiguous, "a rotated env value makes the legacy baseline ambiguous")

	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v1")
	fileV1 := build("env.HASH_TEST_BEDROCK_PROFILE", "us-east-1", 1)
	editedV1 := build("env.HASH_TEST_BEDROCK_PROFILE", "us-east-1", 2)
	ambiguous, err = KeyHashLegacyBedrockProfileAmbiguous(editedV1, fileV1, legacy)
	require.NoError(t, err)
	require.False(t, ambiguous, "a stored key that reproduces the legacy hash means the file changed")

	noProfile := schemas.Key{ID: "k1", Name: "bedrock-profile", Weight: 1, BedrockKeyConfig: &schemas.BedrockKeyConfig{
		Region: schemas.NewSecretVar("us-east-1"),
	}}
	noProfileLegacy, err := LegacyBedrockProfileKeyHash(noProfile)
	require.NoError(t, err)
	ambiguous, err = KeyHashLegacyBedrockProfileAmbiguous(fileV1, noProfile, noProfileLegacy)
	require.NoError(t, err)
	require.False(t, ambiguous, "adding a profile to a key without one is a file edit")

	current, err := GenerateKeyHash(fileV1)
	require.NoError(t, err)
	ambiguous, err = KeyHashLegacyBedrockProfileAmbiguous(fileV1, fileV1, current)
	require.NoError(t, err)
	require.False(t, ambiguous, "marked source hashes are always verifiable")

	// A dashboard edit that changes the stored profile and/or weight is ambiguous when the
	// file's env value rotates, so it must be preserved as a conflict rather than overwritten.
	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v2")
	storedLiteral := build("stored-profile", "us-east-1", 1)
	ambiguous, err = KeyHashLegacyBedrockProfileAmbiguous(fileKey, storedLiteral, legacy)
	require.NoError(t, err)
	require.True(t, ambiguous, "a profile-only dashboard edit must be preserved across env rotation")
	storedEdited := build("stored-profile", "us-east-1", 0.25)
	ambiguous, err = KeyHashLegacyBedrockProfileAmbiguous(fileKey, storedEdited, legacy)
	require.NoError(t, err)
	require.True(t, ambiguous, "a profile and weight dashboard edit must be preserved across env rotation")
	storedRemoved := noProfile
	storedRemoved.Weight = 0.25
	ambiguous, err = KeyHashLegacyBedrockProfileAmbiguous(fileKey, storedRemoved, legacy)
	require.NoError(t, err)
	require.True(t, ambiguous, "stored profile removal plus a weight edit must be preserved across env rotation")

	// Control: adding a profile to an unedited profile-less key is a real file change.
	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v1")
	ambiguous, err = KeyHashLegacyBedrockProfileAmbiguous(fileV1, noProfile, noProfileLegacy)
	require.NoError(t, err)
	require.False(t, ambiguous, "adding a profile to an unedited profile-less key is a file edit")

	// A legacy resolved-profile baseline that included the endpoint flag is also unchanged.
	openAIKey := build("env.HASH_TEST_BEDROCK_PROFILE", "us-east-1", 1)
	openAIKey.UseOpenAIEndpoints = new(true)
	openAILegacy, err := legacyBedrockProfileKeyHashWithOpenAIEndpoints(openAIKey)
	require.NoError(t, err)
	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v2")
	ambiguous, err = KeyHashLegacyBedrockProfileAmbiguous(fileKey, openAIKey, openAILegacy)
	require.NoError(t, err)
	require.False(t, ambiguous, "the openai-endpoints legacy variant must match an unchanged stored key")
	t.Setenv("HASH_TEST_BEDROCK_PROFILE", "team-v1")

	literal := build("team-a", "us-east-1", 1)
	literalLegacy, err := LegacyBedrockProfileKeyHash(literal)
	require.NoError(t, err)
	ambiguous, err = KeyHashLegacyBedrockProfileAmbiguous(literal, literal, literalLegacy)
	require.NoError(t, err)
	require.False(t, ambiguous, "literal profiles are deterministic")
}

// TestConfigConflictHash pins the persisted conflict marker helpers.
func TestConfigConflictHash(t *testing.T) {
	conflict := ConfigConflictHash("abc123")
	require.True(t, IsConfigConflictHash(conflict))
	fileHash, ok := ConfigConflictFileHash(conflict)
	require.True(t, ok)
	require.Equal(t, "abc123", fileHash)

	require.False(t, IsConfigConflictHash("abc123"))
	_, ok = ConfigConflictFileHash("abc123")
	require.False(t, ok)
	_, ok = ConfigConflictFileHash(ConfigConflictHash(""))
	require.False(t, ok, "an empty file hash is not a conflict marker")
}

// TestGenerateKeyHash_UseOpenAIEndpoints pins that use_openai_endpoints is part of the key hash
// and that hashes stored before the field was hashed are still recognized.
func TestGenerateKeyHash_UseOpenAIEndpoints(t *testing.T) {
	falseVal, trueVal := false, true
	base := schemas.Key{ID: "k1", Name: "bedrock-openai", Value: *schemas.NewSecretVar("sk"), Weight: 1}
	nilHash, err := GenerateKeyHash(base)
	require.NoError(t, err)
	withFalse := base
	withFalse.UseOpenAIEndpoints = &falseVal
	falseHash, err := GenerateKeyHash(withFalse)
	require.NoError(t, err)
	require.Equal(t, nilHash, falseHash, "nil and false use_openai_endpoints must hash the same")

	withTrue := base
	withTrue.UseOpenAIEndpoints = &trueVal
	trueHash, err := GenerateKeyHash(withTrue)
	require.NoError(t, err)
	require.NotEqual(t, nilHash, trueHash, "use_openai_endpoints true must change the hash")

	legacy, err := LegacyOpenAIEndpointsKeyHash(withTrue)
	require.NoError(t, err)
	require.Equal(t, nilHash, legacy, "legacy hash omits use_openai_endpoints")
	// The stored key carries the legacy hash (old true key without the new marker).
	legacyDB := withTrue
	legacyDB.ConfigHash = legacy
	ok, err := KeyHashMatchesLegacyOpenAIEndpoints(withTrue, legacyDB, legacy)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = KeyHashMatchesLegacyOpenAIEndpoints(withTrue, legacyDB, trueHash)
	require.NoError(t, err)
	require.False(t, ok)

	edited := withTrue
	edited.Weight = 2
	ok, err = KeyHashMatchesLegacyOpenAIEndpoints(edited, legacyDB, legacy)
	require.NoError(t, err)
	require.False(t, ok, "a real edit must still be detected")

	// A current false baseline hashes the same as an old true baseline; the matcher reports the
	// legacy collision and reconciliation resolves it as an explicit conflict.
	currentFalse := withFalse
	currentFalseHash, err := GenerateKeyHash(currentFalse)
	require.NoError(t, err)
	currentFalse.ConfigHash = currentFalseHash
	ok, err = KeyHashMatchesLegacyOpenAIEndpoints(withTrue, currentFalse, currentFalseHash)
	require.NoError(t, err)
	require.True(t, ok, "the legacy matcher reports the old-true/current-false collision")
}

// TestGenerateKeyHash_AliasesIsOrderIndependent pins the same property for aliases, which is
// also a map: a key whose only change is the encoder's walk order must not be treated as edited.
func TestGenerateKeyHash_AliasesIsOrderIndependent(t *testing.T) {
	build := func(order []string) schemas.Key {
		aliases := schemas.KeyAliases{}
		for _, name := range order {
			aliases[name] = schemas.AliasConfig{ModelID: "upstream-" + name}
		}
		return schemas.Key{ID: "k1", Name: "aliased", Value: *schemas.NewSecretVar("sk"), Aliases: aliases}
	}
	want, err := GenerateKeyHash(build([]string{"a", "b", "c", "d", "e", "f"}))
	require.NoError(t, err)
	for i := 0; i < 40; i++ {
		got, err := GenerateKeyHash(build([]string{"f", "e", "d", "c", "b", "a"}))
		require.NoError(t, err)
		require.Equal(t, want, got, "iteration %d: the hash must not depend on map iteration order", i)
	}
}

// TestLegacyAliasOrderKeyHash_ReproducesTheUnsortedEncoding pins that the legacy hash is
// rebuilt from the exact bytes sonic.Marshal used to feed the hasher before aliases were
// sorted: for two aliases sonic emits one of two orders, and one of them must be ours.
func TestLegacyAliasOrderKeyHash_ReproducesTheUnsortedEncoding(t *testing.T) {
	canonical := "gpt-4o"
	key := schemas.Key{ID: "k1", Name: "aliased", Value: *schemas.NewSecretVar("sk"), Weight: 1, Aliases: schemas.KeyAliases{
		"plain": {ModelID: "upstream-plain"},
		"rich":  {ModelID: "upstream-rich", ModelName: &canonical},
	}}
	unsorted, err := sonic.Marshal(key.Aliases)
	require.NoError(t, err)
	matched := false
	for _, order := range [][]string{{"plain", "rich"}, {"rich", "plain"}} {
		legacy, err := legacyAliasBytes(key.Aliases, order)
		require.NoError(t, err)
		if string(legacy) == string(unsorted) {
			matched = true
		}
	}
	require.True(t, matched, "no legacy ordering reproduces sonic's unsorted bytes %s", unsorted)
}

// TestKeyHashMatchesLegacyAliasOrder pins the upgrade path for keys stored before alias
// hashing was sorted: a config_hash produced under any alias order is recognised as this
// unchanged key, another key's hash is not, a single alias needs no search (both encodings
// coincide), and the search is bounded.
func TestKeyHashMatchesLegacyAliasOrder(t *testing.T) {
	build := func(names ...string) schemas.Key {
		aliases := schemas.KeyAliases{}
		for _, name := range names {
			aliases[name] = schemas.AliasConfig{ModelID: "upstream-" + name}
		}
		return schemas.Key{ID: "k1", Name: "aliased", Value: *schemas.NewSecretVar("sk"), Weight: 1, Aliases: aliases}
	}
	key := build("a", "b", "c", "d")
	sorted, err := GenerateKeyHash(key)
	require.NoError(t, err)

	identity, err := LegacyAliasOrderKeyHash(key, []string{"a", "b", "c", "d"})
	require.NoError(t, err)
	require.Equal(t, sorted, identity, "the sorted order is one of the legacy orders")

	for _, order := range [][]string{{"d", "c", "b", "a"}, {"b", "d", "a", "c"}} {
		legacy, err := LegacyAliasOrderKeyHash(key, order)
		require.NoError(t, err)
		require.NotEqual(t, sorted, legacy, "order %v must hash differently from the sorted form", order)
		ok, err := KeyHashMatchesLegacyAliasOrder(key, legacy)
		require.NoError(t, err)
		require.True(t, ok, "legacy hash for order %v must be recognised", order)
	}

	other, err := GenerateKeyHash(build("a", "b", "c", "x"))
	require.NoError(t, err)
	ok, err := KeyHashMatchesLegacyAliasOrder(key, other)
	require.NoError(t, err)
	require.False(t, ok, "another key's hash must not match")

	edited := key
	edited.Weight = 0.5
	editedLegacy, err := LegacyAliasOrderKeyHash(edited, []string{"d", "c", "b", "a"})
	require.NoError(t, err)
	ok, err = KeyHashMatchesLegacyAliasOrder(key, editedLegacy)
	require.NoError(t, err)
	require.False(t, ok, "a real file edit must still be detected under every legacy order")

	ok, err = KeyHashMatchesLegacyAliasOrder(build("a"), "not-a-hash")
	require.NoError(t, err)
	require.False(t, ok, "a single alias has one encoding, so a mismatch is a real change")

	many := build("a", "b", "c", "d", "e", "f", "g", "h", "i", "j")
	manyLegacy, err := LegacyAliasOrderKeyHash(many, []string{"j", "i", "h", "g", "f", "e", "d", "c", "b", "a"})
	require.NoError(t, err)
	ok, err = KeyHashMatchesLegacyAliasOrder(many, manyLegacy)
	require.NoError(t, err)
	require.False(t, ok, "above maxLegacyMapPermutations the search is skipped and the file wins")
}

// TestGenerateConfigHash_SortedOverridesMarker pins which providers carry the sorted-overrides
// marker: only custom providers with two or more overrides, whose encoding changed. Every
// other provider keeps the hash older builds stored, so upgrading does not look like an edit.
func TestGenerateConfigHash_SortedOverridesMarker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    *ProviderConfig
		marked bool
	}{
		{"not custom", &ProviderConfig{}, false},
		{"no overrides", customProviderWithOverrides(), false},
		{"one override", customProviderWithOverrides("a"), false},
		{"two overrides", customProviderWithOverrides("a", "b"), true},
		{"above the search bound", customProviderWithOverrides("a", "b", "c", "d", "e", "f", "g", "h"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := tc.cfg.GenerateConfigHash("custom")
			require.NoError(t, err)
			require.Equal(t, tc.marked, strings.HasSuffix(h, SortedOverridesConfigHashMarker))
			if !tc.marked && tc.cfg.CustomProviderConfig != nil {
				legacy, err := tc.cfg.LegacyOverrideOrderConfigHash("custom", sortedOverrideNames(tc.cfg))
				require.NoError(t, err)
				require.Equal(t, legacy, h, "a provider whose encoding did not change keeps its stored hash")
			}
		})
	}
}

func sortedOverrideNames(p *ProviderConfig) []schemas.RequestType {
	names := make([]schemas.RequestType, 0, len(p.CustomProviderConfig.RequestPathOverrides))
	for name := range p.CustomProviderConfig.RequestPathOverrides {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// customProviderWithOverrides builds a custom provider config whose request_path_overrides
// holds one entry per named request type.
func customProviderWithOverrides(names ...schemas.RequestType) *ProviderConfig {
	overrides := map[schemas.RequestType]string{}
	for _, name := range names {
		overrides[name] = "/custom/" + string(name)
	}
	return &ProviderConfig{CustomProviderConfig: &schemas.CustomProviderConfig{
		BaseProviderType:     schemas.OpenAI,
		AllowedRequests:      &schemas.AllowedRequests{ChatCompletion: true},
		RequestPathOverrides: overrides,
	}}
}

// TestGenerateConfigHash_RequestPathOverridesOrderIndependent pins that the provider hash
// does not depend on map iteration order: an unchanged custom provider with several
// overrides must hash the same on every call, or reconciliation sees a file edit.
func TestGenerateConfigHash_RequestPathOverridesOrderIndependent(t *testing.T) {
	p := customProviderWithOverrides("a", "b", "c", "d", "e", "f")
	want, err := p.GenerateConfigHash("custom")
	require.NoError(t, err)
	for i := 0; i < 40; i++ {
		got, err := p.GenerateConfigHash("custom")
		require.NoError(t, err)
		require.Equal(t, want, got, "iteration %d: the hash must not depend on map iteration order", i)
	}
}

// TestLegacyOverrideOrderConfigHash_ReproducesTheUnsortedEncoding pins that the legacy hash
// is rebuilt from the exact bytes sonic.Marshal used to feed the hasher before overrides were
// sorted: for two overrides sonic emits one of two orders, and one of them must be ours.
func TestLegacyOverrideOrderConfigHash_ReproducesTheUnsortedEncoding(t *testing.T) {
	cfg := customProviderWithOverrides("chat_completion", "embedding").CustomProviderConfig
	unsorted, err := sonic.Marshal(cfg)
	require.NoError(t, err)
	matched := false
	for _, order := range [][]schemas.RequestType{{"chat_completion", "embedding"}, {"embedding", "chat_completion"}} {
		legacy, err := legacyCustomProviderConfigBytes(cfg, order)
		require.NoError(t, err)
		if string(legacy) == string(unsorted) {
			matched = true
		}
	}
	require.True(t, matched, "no legacy ordering reproduces sonic's unsorted bytes %s", unsorted)
}

// TestConfigHashMatchesLegacyOverrideOrder pins the upgrade path for custom providers stored
// before request_path_overrides hashing was sorted, mirroring the alias one: a config_hash
// produced under any override order is recognised as this unchanged provider, a real edit is
// not, a single override needs no search, and the search is bounded.
func TestConfigHashMatchesLegacyOverrideOrder(t *testing.T) {
	p := customProviderWithOverrides("a", "b", "c", "d")
	sorted, err := p.GenerateConfigHash("custom")
	require.NoError(t, err)

	identity, err := p.LegacyOverrideOrderConfigHash("custom", []schemas.RequestType{"a", "b", "c", "d"})
	require.NoError(t, err)
	require.Equal(t, identity+SortedOverridesConfigHashMarker, sorted, "the sorted order is one of the legacy orders; the sorted hash only adds the marker")

	for _, order := range [][]schemas.RequestType{{"d", "c", "b", "a"}, {"b", "d", "a", "c"}} {
		legacy, err := p.LegacyOverrideOrderConfigHash("custom", order)
		require.NoError(t, err)
		require.NotEqual(t, sorted, legacy, "order %v must hash differently from the sorted form", order)
		ok, err := p.ConfigHashMatchesLegacyOverrideOrder("custom", legacy)
		require.NoError(t, err)
		require.True(t, ok, "legacy hash for order %v must be recognised", order)
	}

	ok, err := p.ConfigHashMatchesLegacyOverrideOrder("custom", mustLegacyConfigHash(t, p, "other", "d", "c", "b", "a"))
	require.NoError(t, err)
	require.False(t, ok, "another provider's hash must not match")

	edited := customProviderWithOverrides("a", "b", "c", "d")
	edited.CustomProviderConfig.IsKeyLess = true
	ok, err = p.ConfigHashMatchesLegacyOverrideOrder("custom", mustLegacyConfigHash(t, edited, "custom", "d", "c", "b", "a"))
	require.NoError(t, err)
	require.False(t, ok, "a real file edit must still be detected under every legacy order")

	ok, err = customProviderWithOverrides("a").ConfigHashMatchesLegacyOverrideOrder("custom", "not-a-hash")
	require.NoError(t, err)
	require.False(t, ok, "a single override has one encoding, so a mismatch is a real change")

	ok, err = (&ProviderConfig{}).ConfigHashMatchesLegacyOverrideOrder("custom", "not-a-hash")
	require.NoError(t, err)
	require.False(t, ok, "a provider that is not custom has nothing to search")

	many := customProviderWithOverrides("a", "b", "c", "d", "e", "f", "g", "h")
	ok, err = many.ConfigHashMatchesLegacyOverrideOrder("custom", mustLegacyConfigHash(t, many, "custom", "h", "g", "f", "e", "d", "c", "b", "a"))
	require.NoError(t, err)
	require.False(t, ok, "above maxLegacyMapPermutations the search is skipped and the file wins")

	ok, err = p.ConfigHashMatchesLegacyOverrideOrder("custom", "deadbeef"+SortedOverridesConfigHashMarker)
	require.NoError(t, err)
	require.False(t, ok, "a stored hash carrying the sorted marker is never a legacy hash")
}

// TestConfigHashLegacyOverrideOrderUnverifiable pins when reconciliation must stop trusting a
// hash mismatch: only for a stored hash on a custom provider with more overrides than the
// legacy search covers. Within the bound the search decides, and a provider without overrides
// never had an unsorted encoding.
func TestConfigHashLegacyOverrideOrderUnverifiable(t *testing.T) {
	names := func(n int) []schemas.RequestType {
		out := make([]schemas.RequestType, n)
		for i := range out {
			out[i] = schemas.RequestType(string(rune('a' + i)))
		}
		return out
	}
	require.False(t, customProviderWithOverrides(names(maxLegacyMapPermutations)...).ConfigHashLegacyOverrideOrderUnverifiable("stored"), "the search covers up to the bound")
	require.True(t, customProviderWithOverrides(names(maxLegacyMapPermutations+1)...).ConfigHashLegacyOverrideOrderUnverifiable("stored"), "above the bound the stored hash cannot be verified")
	require.False(t, customProviderWithOverrides(names(maxLegacyMapPermutations+1)...).ConfigHashLegacyOverrideOrderUnverifiable(""), "a provider with no stored hash has nothing to verify")
	require.False(t, customProviderWithOverrides(names(maxLegacyMapPermutations+1)...).ConfigHashLegacyOverrideOrderUnverifiable("stored"+SortedOverridesConfigHashMarker), "a sorted-era hash is verified by direct compare, so a mismatch is a real edit")
	require.False(t, (&ProviderConfig{}).ConfigHashLegacyOverrideOrderUnverifiable("stored"), "a provider that is not custom has no overrides")
}

func mustLegacyConfigHash(t *testing.T, p *ProviderConfig, providerName string, order ...schemas.RequestType) string {
	t.Helper()
	h, err := p.LegacyOverrideOrderConfigHash(providerName, order)
	require.NoError(t, err)
	return h
}

// TestGenerateMCPClientHash_OpenAPIConfig pins which openapi_config fields take
// part in config.json reconciliation: anything the synthesized server is built
// from drifts the hash, server-computed metadata does not.
func TestGenerateMCPClientHash_OpenAPIConfig(t *testing.T) {
	str := func(s string) *string { return &s }
	base := func(mutate func(c *schemas.MCPOpenAPIConfig)) tables.TableMCPClient {
		cfg := &schemas.MCPOpenAPIConfig{
			Spec:    "openapi: 3.0.0\npaths: {}",
			BaseURL: str("https://api.example.com"),
			SecurityCredentials: map[string]schemas.MCPOpenAPICredential{
				"ApiKey": {Value: schemas.NewSecretVar("env.API_KEY")},
				"Basic":  {Username: schemas.NewSecretVar("u"), Password: schemas.NewSecretVar("p")},
			},
			SpecHash:       "h1",
			OperationCount: 3,
		}
		if mutate != nil {
			mutate(cfg)
		}
		return tables.TableMCPClient{Name: "petstore", ConnectionType: "openapi", AuthType: "none", OpenAPIConfig: cfg}
	}
	hashOf := func(c tables.TableMCPClient) string {
		h, err := GenerateMCPClientHash(c)
		require.NoError(t, err)
		return h
	}
	reference := hashOf(base(nil))

	assert.Equal(t, reference, hashOf(base(nil)), "deterministic")
	assert.Equal(t, reference, hashOf(base(func(c *schemas.MCPOpenAPIConfig) { c.SpecHash = "h2"; c.OperationCount = 9; c.SpecTitle = "x" })), "metadata does not drift the hash")

	for name, mutate := range map[string]func(c *schemas.MCPOpenAPIConfig){
		"spec":             func(c *schemas.MCPOpenAPIConfig) { c.Spec += "\n# edited" },
		"base url":         func(c *schemas.MCPOpenAPIConfig) { c.BaseURL = str("https://other.example.com") },
		"base url cleared": func(c *schemas.MCPOpenAPIConfig) { c.BaseURL = nil },
		"credential ref": func(c *schemas.MCPOpenAPIConfig) {
			c.SecurityCredentials["ApiKey"] = schemas.MCPOpenAPICredential{Value: schemas.NewSecretVar("env.OTHER")}
		},
		"credential value": func(c *schemas.MCPOpenAPIConfig) {
			c.SecurityCredentials["Basic"] = schemas.MCPOpenAPICredential{Username: schemas.NewSecretVar("u"), Password: schemas.NewSecretVar("p2")}
		},
		"credential added": func(c *schemas.MCPOpenAPIConfig) {
			c.SecurityCredentials["Bearer"] = schemas.MCPOpenAPICredential{Value: schemas.NewSecretVar("t")}
		},
		"include deprecated": func(c *schemas.MCPOpenAPIConfig) { c.IncludeDeprecated = true },
		"response cap":       func(c *schemas.MCPOpenAPIConfig) { c.MaxResponseBytes = 1024 },
	} {
		assert.NotEqual(t, reference, hashOf(base(mutate)), "%s must drift the hash", name)
	}

	// Spec given by reference instead of content hashes by that reference.
	fileOnly := hashOf(base(func(c *schemas.MCPOpenAPIConfig) { c.Spec = ""; c.SpecFile = str("specs/petstore.yaml") }))
	urlOnly := hashOf(base(func(c *schemas.MCPOpenAPIConfig) { c.Spec = ""; c.SpecURL = str("https://x/openapi.json") }))
	assert.NotEqual(t, reference, fileOnly)
	assert.NotEqual(t, fileOnly, urlOnly)

	// spec_url also drifts the hash beside an inline spec: relative servers (and
	// Swagger 2.0 docs without a host) resolve against it, so it picks the upstream.
	inlineWithURL := func(u string) string {
		return hashOf(base(func(c *schemas.MCPOpenAPIConfig) { c.SpecURL = str(u) }))
	}
	assert.NotEqual(t, reference, inlineWithURL("https://a.example/openapi.json"))
	assert.NotEqual(t, inlineWithURL("https://a.example/openapi.json"), inlineWithURL("https://b.example/openapi.json"), "changing only spec_url must drift the hash")

	// An empty base_url means the same as none: use the document's server.
	assert.Equal(t, hashOf(base(func(c *schemas.MCPOpenAPIConfig) { c.BaseURL = nil })), hashOf(base(func(c *schemas.MCPOpenAPIConfig) { c.BaseURL = str("") })), "an empty base_url must hash like a missing one")

	// Fields are framed, so a value cannot impersonate a following field.
	oneCred := func(value string, includeDeprecated bool) string {
		return hashOf(base(func(c *schemas.MCPOpenAPIConfig) {
			c.SecurityCredentials = map[string]schemas.MCPOpenAPICredential{"Z": {Value: schemas.NewSecretVar(value)}}
			c.IncludeDeprecated = includeDeprecated
		}))
	}
	assert.NotEqual(t, oneCred("k", true), oneCred("kopenapi_include_deprecated:true", false), "a credential value must not collide with the include_deprecated flag")

	// A non-openapi client is unaffected by the new block.
	plain := tables.TableMCPClient{Name: "remote", ConnectionType: "http", AuthType: "headers"}
	before, err := GenerateMCPClientHash(plain)
	require.NoError(t, err)
	after, err := GenerateMCPClientHash(plain)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

// TestGenerateMCPClientHash_MaxProtocolVersion: an omitted cap leaves stored hashes as they were,
// a declared one drifts the hash so a config.json edit is synced.
func TestGenerateMCPClientHash_MaxProtocolVersion(t *testing.T) {
	hash := func(version string) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", MaxProtocolVersion: version})
		require.NoError(t, err)
		return h
	}
	before, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers"})
	require.NoError(t, err)
	assert.Equal(t, before, hash(""))
	assert.NotEqual(t, before, hash(schemas.MCPProtocolVersion20250618))
	assert.NotEqual(t, hash(schemas.MCPProtocolVersion20250618), hash(schemas.MCPMaxProtocolVersionAuto))
}

// TestGenerateMCPClientHash_Description: an unset description leaves stored hashes as they were,
// a declared one drifts the hash so a config.json edit is synced.
func TestGenerateMCPClientHash_Description(t *testing.T) {
	hash := func(description string) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", Description: description})
		require.NoError(t, err)
		return h
	}
	before, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers"})
	require.NoError(t, err)
	assert.Equal(t, before, hash(""), "an unset description must not move existing stored hashes")
	assert.NotEqual(t, before, hash("Dashboards and alerts"), "setting a description must drift the hash")
	assert.NotEqual(t, hash("Dashboards and alerts"), hash("Prometheus queries"), "editing a description must drift the hash")

	// A description that ends in the text a later flag writes must not hash as that flag being on.
	flagged := func(description string, codeMode bool, perUser *bool) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", Description: description, IsCodeModeClient: codeMode, PerUserDiscovery: perUser})
		require.NoError(t, err)
		return h
	}
	assert.NotEqual(t, flagged("x", true, nil), flagged("xis_code_mode_client:true", false, nil), "is_code_mode_client")
	assert.NotEqual(t, flagged("x", false, schemas.Ptr(true)), flagged("xper_user_discovery:true", false, nil), "per_user_discovery")
}

// Unset allow-lists leave the hash as it was; [] and a list each drift it, so editing them in
// config.json is reconciled.
func TestGenerateMCPClientHash_ExposeLists(t *testing.T) {
	hash := func(prompts, resources schemas.WhiteList) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", PromptsToExpose: prompts, ResourcesToExpose: resources})
		require.NoError(t, err)
		return h
	}
	before, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers"})
	require.NoError(t, err)
	assert.Equal(t, before, hash(nil, nil))
	assert.NotEqual(t, before, hash(schemas.WhiteList{}, nil))
	assert.NotEqual(t, hash(schemas.WhiteList{}, nil), hash(schemas.WhiteList{"review"}, nil))
	assert.NotEqual(t, hash(schemas.WhiteList{"review"}, nil), hash(nil, schemas.WhiteList{"review"}), "the two lists hash apart")
	assert.NotEqual(t, hash(schemas.WhiteList{"review,approve"}, nil), hash(schemas.WhiteList{"review", "approve"}, nil), "entry boundaries count")
}

// TestGenerateMCPClientHash_PerUserDiscovery pins the flag's hash contract:
// unset and false contribute nothing (a stored hash from before the field
// existed must keep matching a file entry that still omits it), and true
// drifts the hash so flipping per_user_discovery in config.json triggers
// reconciliation.
func TestGenerateMCPClientHash_PerUserDiscovery(t *testing.T) {
	base := func(perUserDiscovery *bool) tables.TableMCPClient {
		return tables.TableMCPClient{
			Name:             "client",
			ConnectionType:   "http",
			AuthType:         "per_user_headers",
			PerUserDiscovery: perUserDiscovery,
		}
	}

	unsetHash, err := GenerateMCPClientHash(base(nil))
	require.NoError(t, err)
	offHash, err := GenerateMCPClientHash(base(schemas.Ptr(false)))
	require.NoError(t, err)
	onHash, err := GenerateMCPClientHash(base(schemas.Ptr(true)))
	require.NoError(t, err)

	assert.Equal(t, unsetHash, offHash, "an omitted per_user_discovery must hash like false")
	assert.NotEqual(t, offHash, onHash, "flipping per_user_discovery must drift the hash")
}

// TestGenerateMCPClientHash_LastUserCredential: an inherited last_user_credential
// leaves the hash as it was, and each override drifts it.
func TestGenerateMCPClientHash_LastUserCredential(t *testing.T) {
	hash := func(mode schemas.MCPLastUserCredential) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "per_user_oauth", LastUserCredential: mode})
		require.NoError(t, err)
		return h
	}
	base, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "per_user_oauth"})
	require.NoError(t, err)
	assert.Equal(t, base, hash(schemas.MCPLastUserCredentialInherit), "inherit must not change an existing hash")
	assert.NotEqual(t, base, hash(schemas.MCPLastUserCredentialEnabled))
	assert.NotEqual(t, base, hash(schemas.MCPLastUserCredentialDisabled))
	assert.NotEqual(t, hash(schemas.MCPLastUserCredentialEnabled), hash(schemas.MCPLastUserCredentialDisabled))
}

// TestGenerateMCPClientHash_CodeMode: is_code_mode_client false and an inherited server_type_on_slug leave
// stored hashes as they were; turning code mode on, or overriding it on the slug, drifts the hash so a
// config.json edit is synced.
func TestGenerateMCPClientHash_CodeMode(t *testing.T) {
	hash := func(codeMode bool, slug schemas.MCPServerTypeOnSlug) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", IsCodeModeClient: codeMode, ServerTypeOnSlug: slug})
		require.NoError(t, err)
		return h
	}
	before, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers"})
	require.NoError(t, err)

	inherit, enabled, disabled := schemas.MCPServerTypeOnSlugInherit, schemas.MCPServerTypeOnSlugEnabled, schemas.MCPServerTypeOnSlugDisabled
	assert.Equal(t, before, hash(false, inherit), "code mode off and inherited must not move existing stored hashes")
	assert.NotEqual(t, before, hash(true, inherit), "turning is_code_mode_client on must drift the hash")
	assert.NotEqual(t, before, hash(false, enabled), "an enabled override must drift the hash")
	assert.NotEqual(t, before, hash(false, disabled), "a disabled override must drift the hash")
	assert.NotEqual(t, hash(false, enabled), hash(false, disabled), "enabled and disabled hash apart")
	assert.NotEqual(t, hash(true, inherit), hash(false, enabled), "code mode everywhere and only on the slug hash apart")
}

// TestMCPClientHashMatchesLegacy: a hash stored by a build that did not hash is_code_mode_client, or
// tool_pricing, is recognised for the same client, and nothing else is, so a real config.json edit is never
// mistaken for it. Every older formula left the prices out, so a code-mode client stored before code mode
// was hashed matches with neither.
func TestMCPClientHashMatchesLegacy(t *testing.T) {
	hash := func(m tables.TableMCPClient) string {
		t.Helper()
		h, err := GenerateMCPClientHash(m)
		require.NoError(t, err)
		return h
	}
	match := func(m tables.TableMCPClient, stored string, storedCodeMode bool) bool {
		t.Helper()
		ok, err := MCPClientHashMatchesLegacy(m, stored, storedCodeMode)
		require.NoError(t, err)
		return ok
	}
	row := tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", IsCodeModeClient: true, ToolsToExecute: []string{"*"}}
	without := func(codeMode bool, prices map[string]float64) tables.TableMCPClient {
		m := row
		m.IsCodeModeClient = codeMode
		m.ToolPricing = prices
		return m
	}
	prices := map[string]float64{"search": 0.25}
	priced := without(true, prices)
	preCodeMode := hash(without(false, nil))
	prePricing := hash(without(true, nil))
	require.NotEqual(t, preCodeMode, hash(row), "fixture check: the formula changed for a code-mode client")
	require.NotEqual(t, prePricing, hash(priced), "fixture check: the formula changed for a priced client")

	// Code mode alone, as before tool_pricing joined the hash.
	assert.True(t, match(row, preCodeMode, true), "the same code-mode client under the old formula")
	assert.False(t, match(row, hash(row), true), "a current hash is not a legacy one")
	assert.False(t, match(row, "", true), "no stored hash")
	assert.False(t, match(without(false, nil), preCodeMode, false), "a client without code mode hashes the same under both formulas")
	assert.False(t, match(row, preCodeMode, false), "config.json turning code mode on for a stored client without it is a file edit")
	edited := row
	edited.ToolsToExecute = []string{"echo"}
	assert.False(t, match(edited, preCodeMode, true), "a real config.json edit is not a legacy hash")

	// Tool pricing, alone and with code mode.
	assert.True(t, match(priced, prePricing, true), "a priced code-mode client hashed without its prices")
	assert.True(t, match(without(false, prices), hash(without(false, nil)), false), "a priced client without code mode hashed without its prices")
	assert.True(t, match(priced, preCodeMode, true), "a priced code-mode client hashed without prices or code mode")
	assert.False(t, match(priced, preCodeMode, false), "config.json turning code mode on is a file edit, priced or not")
	assert.False(t, match(priced, hash(without(false, prices)), true), "no build hashed prices without code mode")
	assert.False(t, match(priced, hash(priced), true), "a current priced hash is not a legacy one")
	pricedEdit := without(true, prices)
	pricedEdit.ToolsToExecute = []string{"echo"}
	assert.False(t, match(pricedEdit, prePricing, true), "adding prices together with another edit is a file edit")
	assert.Equal(t, prices, priced.ToolPricing, "the caller's row keeps its prices")
}

// TestGenerateMCPClientHash_ToolPricing: tool prices drift the hash, so a price edited in config.json is a
// config change, while a client without prices keeps the hash it had before prices were hashed. Prices hash
// in tool order, so the same prices hash alike however their map was built.
func TestGenerateMCPClientHash_ToolPricing(t *testing.T) {
	hash := func(prices map[string]float64) string {
		t.Helper()
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", ToolPricing: prices})
		require.NoError(t, err)
		return h
	}
	unpriced := hash(nil)
	assert.Equal(t, unpriced, hash(map[string]float64{}), "an empty price list hashes as none")
	priced := hash(map[string]float64{"search": 0.25})
	assert.NotEqual(t, unpriced, priced, "adding a price is a change")
	assert.NotEqual(t, priced, hash(map[string]float64{"search": 0.5}), "changing only a price is a change")
	assert.NotEqual(t, priced, hash(map[string]float64{"fetch": 0.25}), "pricing another tool is a change")
	assert.NotEqual(t, hash(map[string]float64{"a": 1, "b": 2}), hash(map[string]float64{"a": 2, "b": 1}), "a price stays tied to its tool")

	tools := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel"}
	want := ""
	for round := range 20 {
		// Each round inserts the tools from a different start; maps also iterate in random order.
		prices := make(map[string]float64, len(tools))
		for i := range tools {
			tool := tools[(round+i)%len(tools)]
			prices[tool] = float64(len(tool)) / 100
		}
		got := hash(prices)
		if want == "" {
			want = got
		}
		require.Equal(t, want, got, "the same prices hash alike whatever order their map was built in")
	}
}
