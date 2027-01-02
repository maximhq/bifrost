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

	legacy, err := MCPClientLegacyHash(base(""))
	require.NoError(t, err)
	assert.Equal(t, "4e079178fdf0b46b348e3f1b415589e6bd519a73a280faf9200ad204ad389edf", legacy,
		"an omitted slug must not move the hash the formula had before the field")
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

	legacy, err := MCPClientLegacyHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers"})
	require.NoError(t, err)
	assert.Equal(t, "4e079178fdf0b46b348e3f1b415589e6bd519a73a280faf9200ad204ad389edf", legacy,
		"unset values must not move the hash the formula had before the fields")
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
	hash := func(cfg *schemas.AWSSigV4Config) string {
		h, err := GenerateMCPClientHash(tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "aws_sigv4", AWSSigV4: cfg})
		require.NoError(t, err)
		return h
	}
	sigv4 := func(region, role string) *schemas.AWSSigV4Config {
		cfg := &schemas.AWSSigV4Config{Region: schemas.NewSecretVar(region)}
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
	older := func(m tables.TableMCPClient) string {
		t.Helper()
		h, err := MCPClientLegacyHash(m)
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
	preCodeMode := older(without(false, nil))
	prePricing := older(without(true, nil))
	require.NotEqual(t, preCodeMode, older(row), "fixture check: the formula changed for a code-mode client")
	require.NotEqual(t, prePricing, older(priced), "fixture check: the formula changed for a priced client")

	// Code mode alone, as before tool_pricing joined the hash.
	assert.True(t, match(row, preCodeMode, true), "the same code-mode client under the old formula")
	assert.False(t, match(row, hash(row), true), "a current hash is not a legacy one")
	assert.False(t, match(row, "", true), "no stored hash")
	assert.True(t, match(without(false, nil), preCodeMode, false), "a client without code mode hashes the same under both older formulas, so the stored one is the same file")
	assert.False(t, match(row, preCodeMode, false), "config.json turning code mode on for a stored client without it is a file edit")
	edited := row
	edited.ToolsToExecute = []string{"echo"}
	assert.False(t, match(edited, preCodeMode, true), "a real config.json edit is not a legacy hash")

	// Tool pricing, alone and with code mode.
	assert.True(t, match(priced, prePricing, true), "a priced code-mode client hashed without its prices")
	assert.True(t, match(without(false, prices), older(without(false, nil)), false), "a priced client without code mode hashed without its prices")
	assert.True(t, match(priced, preCodeMode, true), "a priced code-mode client hashed without prices or code mode")
	assert.False(t, match(priced, preCodeMode, false), "config.json turning code mode on is a file edit, priced or not")
	assert.False(t, match(priced, older(without(false, prices)), true), "no build hashed prices without code mode")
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

// Hashes a build from before these fields were hashed stored for the client below (and for the
// same client with a price, and with code mode on), pinned so that a default never moves them.
const (
	mcpHashBaseBeforeNewFields   = "dba8570c0d8909e3c149ff0aec1a66bb052998a8869cdd2df6d2efab36925d9f"
	mcpHashPricedBeforeNewFields = "75ff8f204786e4ea4c2852bdd4706f97b0e2b3d7a871595371e337e4673b91e4"
)

func mcpHashFieldsClient() tables.TableMCPClient {
	return tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", ToolsToExecute: schemas.WhiteList{"*"}}
}

func mcpHashOf(t *testing.T, m tables.TableMCPClient) string {
	t.Helper()
	h, err := GenerateMCPClientHash(m)
	require.NoError(t, err)
	return h
}

type mcpHashFieldRow struct {
	name string
	set  func(m *tables.TableMCPClient)
}

func mcpHashFieldRows() []mcpHashFieldRow {
	f := false
	return []mcpHashFieldRow{
		{"tools_to_auto_execute", func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"a", "b"} }},
		{"tools_to_auto_execute_all", func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"*"} }},
		{"allowed_extra_headers", func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-a", "x-b"} }},
		{"is_ping_available_false", func(m *tables.TableMCPClient) { m.IsPingAvailable = &f }},
		{"allow_by_default", func(m *tables.TableMCPClient) { m.AllowByDefault = true }},
		{"require_public_target", func(m *tables.TableMCPClient) { m.RequirePublicTarget = true }},
		{"max_instructions_length", func(m *tables.TableMCPClient) { m.MaxInstructionsLength = 5000 }},
	}
}

func mcpLegacyHashOf(t *testing.T, m tables.TableMCPClient) string {
	t.Helper()
	h, err := MCPClientLegacyHash(m)
	require.NoError(t, err)
	return h
}

func TestGenerateMCPClientHash_DefaultsKeepTheLegacyFormula(t *testing.T) {
	base := mcpHashFieldsClient()
	assert.Equal(t, mcpHashBaseBeforeNewFields, mcpLegacyHashOf(t, base))

	tr := true
	defaults := mcpHashFieldsClient()
	defaults.ToolsToAutoExecute = schemas.WhiteList{}
	defaults.AllowedExtraHeaders = schemas.WhiteList{}
	defaults.IsPingAvailable = &tr
	assert.Equal(t, mcpHashBaseBeforeNewFields, mcpLegacyHashOf(t, defaults), "the legacy formula reads none of the six fields")
	assert.Equal(t, mcpHashOf(t, base), mcpHashOf(t, defaults), "an empty list allows nothing, as an omitted one does, and a missing is_ping_available is true")

	priced := mcpHashFieldsClient()
	priced.ToolPricing = map[string]float64{"search": 0.5}
	assert.Equal(t, mcpHashPricedBeforeNewFields, mcpLegacyHashOf(t, priced))
}

func TestGenerateMCPClientHash_EveryClientMovesToTheNewFormat(t *testing.T) {
	base := mcpHashFieldsClient()
	assert.NotEqual(t, mcpLegacyHashOf(t, base), mcpHashOf(t, base), "a client that sets none of the six fields must not hash as it did before, or its stored hash could not be told from a current one")
	assert.Len(t, mcpHashOf(t, base), 64)
}

func TestGenerateMCPClientHash_NewFieldsDriftTheHash(t *testing.T) {
	seen := map[string]string{mcpHashOf(t, mcpHashFieldsClient()): "default"}
	for _, row := range mcpHashFieldRows() {
		m := mcpHashFieldsClient()
		row.set(&m)
		h := mcpHashOf(t, m)
		assert.NotEqual(t, mcpHashOf(t, mcpHashFieldsClient()), h, "%s must drift the hash", row.name)
		if other, dup := seen[h]; dup {
			t.Errorf("%s hashes the same as %s", row.name, other)
		}
		seen[h] = row.name
	}
}

func TestGenerateMCPClientHash_NewFieldValuesMatter(t *testing.T) {
	hash := func(set func(m *tables.TableMCPClient)) string {
		m := mcpHashFieldsClient()
		set(&m)
		return mcpHashOf(t, m)
	}
	assert.NotEqual(t,
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"a"} }),
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"b"} }))
	assert.NotEqual(t,
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-a"} }),
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-b"} }))
	assert.NotEqual(t,
		hash(func(m *tables.TableMCPClient) { m.MaxInstructionsLength = 5000 }),
		hash(func(m *tables.TableMCPClient) { m.MaxInstructionsLength = 6000 }))
	assert.NotEqual(t,
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"a"} }),
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"a"} }),
		"the same names in two lists are two settings")
	assert.Equal(t,
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"b", "a"} }),
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"a", "b"} }),
		"the order of a list carries no meaning")
	assert.Equal(t,
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-b", "x-a"} }),
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-a", "x-b"} }))
}

func TestMCPClientHashMatchesLegacy_NewFields(t *testing.T) {
	all := mcpHashFieldsClient()
	for _, row := range mcpHashFieldRows() {
		if row.name == "tools_to_auto_execute_all" {
			continue
		}
		row.set(&all)
	}
	rows := append(mcpHashFieldRows(), mcpHashFieldRow{"all_together", func(m *tables.TableMCPClient) { *m = all }})

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			m := mcpHashFieldsClient()
			row.set(&m)
			ok, err := MCPClientHashMatchesLegacy(m, mcpHashBaseBeforeNewFields, false)
			require.NoError(t, err)
			assert.True(t, ok, "a client that sets %s, stored by a build that did not hash it, is the same file", row.name)

			ok, err = MCPClientHashMatchesLegacy(m, mcpHashOf(t, m), false)
			require.NoError(t, err)
			assert.False(t, ok, "a stored hash of the current format is never legacy, or an edit to only these fields could not be applied")

			m.Description = "edited in the file"
			ok, err = MCPClientHashMatchesLegacy(m, mcpHashBaseBeforeNewFields, false)
			require.NoError(t, err)
			assert.False(t, ok, "an edit to a field that was hashed is a file edit whatever else changed")

			m = mcpHashFieldsClient()
			row.set(&m)
			ok, err = MCPClientHashMatchesLegacy(m, mcpHashBaseBeforeNewFields+"0", false)
			require.NoError(t, err)
			assert.False(t, ok, "a hash of no known form is not legacy")
		})
	}
}

func TestMCPClientHashMatchesLegacy_NewFieldsOnTopOfOlderGenerations(t *testing.T) {
	for _, row := range mcpHashFieldRows() {
		t.Run(row.name, func(t *testing.T) {
			priced := mcpHashFieldsClient()
			priced.ToolPricing = map[string]float64{"search": 0.5}
			row.set(&priced)
			ok, err := MCPClientHashMatchesLegacy(priced, mcpHashPricedBeforeNewFields, false)
			require.NoError(t, err)
			assert.True(t, ok, "stored before the new fields and after tool pricing")
			ok, err = MCPClientHashMatchesLegacy(priced, mcpHashBaseBeforeNewFields, false)
			require.NoError(t, err)
			assert.True(t, ok, "stored before the new fields and before tool pricing")

			code := mcpHashFieldsClient()
			code.IsCodeModeClient = true
			row.set(&code)
			ok, err = MCPClientHashMatchesLegacy(code, mcpHashBaseBeforeNewFields, true)
			require.NoError(t, err)
			assert.True(t, ok, "stored before the new fields and before code mode")
			ok, err = MCPClientHashMatchesLegacy(code, mcpHashBaseBeforeNewFields, false)
			require.NoError(t, err)
			assert.False(t, ok, "code mode newly declared is a file edit")
		})
	}
}
