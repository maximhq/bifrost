package configstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateVirtualKeyHashCoversRelayAccess(t *testing.T) {
	hash := func(vk tables.TableVirtualKey) string {
		t.Helper()
		h, err := GenerateVirtualKeyHash(vk)
		require.NoError(t, err)
		return h
	}
	base := tables.TableVirtualKey{ID: "vk-1", Name: "prod", Value: *schemas.NewSecretVar("sk-bf-1")}
	plain := hash(base)

	// The deprecated relay_grants hashes as it did before routes existed (pinned against main), so
	// a config.json key that still uses it never resyncs on upgrade.
	granted := base
	granted.RelayGrants = []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily"}, {RelayName: "exa"}}
	require.Equal(t, "d18ed12bed65d1724376baefb514531bbc8d0de8e83c61316fd16e646a15d53d", hash(granted), "the relay_grants hash changed")
	reordered := base
	reordered.RelayGrants = []tables.TableVirtualKeyRelayGrant{{RelayName: "exa"}, {RelayName: "tavily"}}
	require.NotEqual(t, plain, hash(granted), "declared grants are a change")
	require.Equal(t, hash(granted), hash(reordered), "file order does not move the hash")
	cleared := base
	cleared.RelayGrants = []tables.TableVirtualKeyRelayGrant{}
	require.NotEqual(t, hash(granted), hash(cleared), "clearing the grants is a change")

	all := base
	all.RelayConfigs = []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: schemas.WhiteList{"*"}}}
	some := base
	some.RelayConfigs = []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: schemas.WhiteList{"11111111-1111-4111-8111-111111111111"}}}
	none := base
	none.RelayConfigs = []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily"}}
	allBoth := base
	allBoth.RelayConfigs = []tables.TableVirtualKeyRelayGrant{{RelayName: "exa", Routes: schemas.WhiteList{"*"}}, {RelayName: "tavily", Routes: schemas.WhiteList{"*"}}}
	require.Equal(t, hash(granted), hash(allBoth), "relay_configs granting the same whole relays keeps the relay_grants hash")
	require.NotEqual(t, hash(all), hash(some), "the route list is part of the declaration")
	require.NotEqual(t, hash(all), hash(none), "no routes is not every route")
	both := all
	both.RelayGrants = granted.RelayGrants
	require.Equal(t, hash(all), hash(both), "relay_configs wins, so relay_grants beside it is not hashed")
}

// TestGenerateRelayHash pins the relay hash formula and what moves it. The expected value is
// fixed: a change to it means every relay stored with the old hash re-syncs from config.json on
// the next start, overwriting its dashboard edits, so it must be deliberate.
func TestGenerateRelayHash(t *testing.T) {
	hash := func(cfg *schemas.RelayConfig) string {
		t.Helper()
		h, err := GenerateRelayHash(cfg)
		require.NoError(t, err)
		return h
	}
	base := hash(testRelay("tavily"))
	require.Equal(t, "3c41116c68d2f3846670e8bca7b6f0fc2639e1ef1f87515fb939ae6e1c102b3a", base, "the relay hash formula changed")

	// Map encoding is sorted, so iteration order never moves the hash.
	headers := testRelay("tavily")
	headers.ExtraHeaders = map[string]schemas.SecretVar{}
	for _, name := range []string{"X-A", "X-B", "X-C", "X-D", "X-E", "X-F"} {
		headers.ExtraHeaders[name] = *schemas.NewSecretVar("v-" + name)
	}
	headers.Routes[0].Headers = map[string]string{"X-Amz-Target": "Textract.*", "X-Other": "a", "X-Third": "b"}
	first := hash(headers)
	for range 20 {
		require.Equal(t, first, hash(headers), "map order does not move the hash")
	}

	// Every secret hashes its reference, so a rotated env value is not a config change.
	fromEnv := func() *schemas.RelayConfig {
		cfg := testRelay("tavily")
		ref := schemas.NewSecretVar("env.RELAY_HASH_TOKEN")
		cfg.Credential = &schemas.RelayCredential{Value: ref, AWS: &schemas.RelayAWSCredential{
			AccessKey: ref, SecretKey: ref, SessionToken: ref, Region: ref, RoleARN: ref, ExternalID: ref, SessionName: ref,
		}}
		cfg.ExtraHeaders = map[string]schemas.SecretVar{"X-Tenant": *ref}
		cfg.ProxyConfig = &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: ref, Username: ref, Password: ref, CACertPEM: ref}
		return cfg
	}
	t.Setenv("RELAY_HASH_TOKEN", "first-value")
	beforeRotation := hash(fromEnv())
	t.Setenv("RELAY_HASH_TOKEN", "rotated-value")
	require.Equal(t, beforeRotation, hash(fromEnv()), "a rotated env value keeps the hash")
	require.NotEqual(t, base, beforeRotation, "a reference and a literal hash apart")

	changes := map[string]func(*schemas.RelayConfig){
		"description":        func(c *schemas.RelayConfig) { c.Description = "web search" },
		"base_url":           func(c *schemas.RelayConfig) { c.BaseURL = "https://other.example.com" },
		"auth type":          func(c *schemas.RelayConfig) { c.Auth.Type = schemas.RelayAuthHeader },
		"literal credential": func(c *schemas.RelayConfig) { c.Credential.Value = schemas.NewSecretVar("tvly-other") },
		"extra header value": func(c *schemas.RelayConfig) { c.ExtraHeaders["X-Tenant"] = *schemas.NewSecretVar("other") },
		"aws credential": func(c *schemas.RelayConfig) {
			c.Credential.AWS = &schemas.RelayAWSCredential{Region: schemas.NewSecretVar("us-east-1")}
		},
		"proxy": func(c *schemas.RelayConfig) {
			c.ProxyConfig = &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://proxy:3128")}
		},
		"network block":            func(c *schemas.RelayConfig) { c.Network = &schemas.RelayNetworkConfig{TimeoutSeconds: 5} },
		"explicit zero fee":        func(c *schemas.RelayConfig) { c.Usage.CostPerRequest = schemas.Ptr(0.0) },
		"unset fee":                func(c *schemas.RelayConfig) { c.Usage.CostPerRequest = nil },
		"route disabled":           func(c *schemas.RelayConfig) { c.Routes[0].Enabled = schemas.Ptr(false) },
		"route enabled explicitly": func(c *schemas.RelayConfig) { c.Routes[0].Enabled = schemas.Ptr(true) },
		"added route": func(c *schemas.RelayConfig) {
			c.Routes = append(c.Routes, schemas.RelayRouteConfig{Method: "POST", Path: "/extract"})
		},
		"streaming": func(c *schemas.RelayConfig) {
			c.Streaming = &schemas.RelayStreamingConfig{Paths: []string{"/stream/**"}}
		},
		"skip_route_check":     func(c *schemas.RelayConfig) { c.SkipRouteCheck = true },
		"ignore_upstream_cost": func(c *schemas.RelayConfig) { c.IgnoreUpstreamCost = true },
		"body_overrides": func(c *schemas.RelayConfig) {
			c.BodyOverrides = map[string]json.RawMessage{"include_usage": json.RawMessage("true")}
		},
		"route body_overrides": func(c *schemas.RelayConfig) {
			c.Routes[0].BodyOverrides = map[string]json.RawMessage{"include_usage": json.RawMessage("true")}
		},
	}
	for name, change := range changes {
		cfg := testRelay("tavily")
		change(cfg)
		require.NotEqual(t, base, hash(cfg), "%s is a change", name)
	}

	// Routes keep their order: the first match wins.
	ordered := testRelay("tavily")
	ordered.Routes = append(ordered.Routes, schemas.RelayRouteConfig{Method: "POST", Path: "/extract"})
	reordered := testRelay("tavily")
	reordered.Routes = append([]schemas.RelayRouteConfig{{Method: "POST", Path: "/extract"}}, reordered.Routes...)
	require.NotEqual(t, hash(ordered), hash(reordered), "reordering routes is a change")
}

// Telemetry values are hashed length-prefixed: concatenated, a drop attribute or header that
// contains the next field's text hashed like two shorter values, so reconciliation missed a
// real change.
func TestGenerateClientConfigHash_TelemetryValuesAreUnambiguous(t *testing.T) {
	hashOf := func(telemetry *tables.ClientGatewayTelemetryConfig) string {
		t.Helper()
		c := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true,
			OAuth2ServerConfig: &tables.OAuth2ServerConfig{Gateways: &tables.ClientGatewaysConfig{ClaudeCode: &tables.ClaudeCodeGatewayConfig{Enabled: true, Telemetry: telemetry}}}}
		h, err := c.GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}
	dest := func(headers map[string]string) []tables.ClientGatewayTelemetryDestination {
		d := tables.ClientGatewayTelemetryDestination{Endpoint: schemas.NewSecretVar("https://otel.example.com"), Headers: map[string]*schemas.SecretVar{}}
		for k, v := range headers {
			d.Headers[k] = schemas.NewSecretVar(v)
		}
		return []tables.ClientGatewayTelemetryDestination{d}
	}

	require.NotEqual(t,
		hashOf(&tables.ClientGatewayTelemetryConfig{Enabled: true, Destinations: dest(nil), DropAttributes: []string{"prompt", "completion"}}),
		hashOf(&tables.ClientGatewayTelemetryConfig{Enabled: true, Destinations: dest(nil), DropAttributes: []string{"promptgateways.claude_code.telemetry.drop:completion"}}),
		"two drop attributes must not hash like one that contains the separator")
	require.NotEqual(t,
		hashOf(&tables.ClientGatewayTelemetryConfig{Enabled: true, Destinations: dest(map[string]string{"a": "val:x", "b": "val:y"})}),
		hashOf(&tables.ClientGatewayTelemetryConfig{Enabled: true, Destinations: dest(map[string]string{"a": "val:xgateways.claude_code.telemetry.header:b=val:y"})}),
		"two headers must not hash like one whose value contains the next header")
}

// TestGenerateClientConfigHash_GatewayAfterRedirectURIsIsUnambiguous pins that a redirect URI
// ending in the gateway marker does not hash like that URI plus a real gateway block.
func TestGenerateClientConfigHash_GatewayAfterRedirectURIsIsUnambiguous(t *testing.T) {
	hashOf := func(uri string, gateways *tables.ClientGatewaysConfig) string {
		t.Helper()
		c := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true,
			OAuth2ServerConfig: &tables.OAuth2ServerConfig{AllowedRedirectURIs: []string{uri}, Gateways: gateways}}
		h, err := c.GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}
	require.NotEqual(t,
		hashOf("https://example.test/callback", &tables.ClientGatewaysConfig{ClaudeCode: &tables.ClaudeCodeGatewayConfig{Enabled: true}}),
		hashOf("https://example.test/callbackgateways.claude_code.enabled:true", nil))
}

// bifrost_url and bifrost_mcp_allow_writes are hashed so that where one ends is
// unambiguous: written as plain "prefix + value", a URL whose path ends in the
// next field's text hashed the same as a shorter URL with that field set. Both
// unset keeps the bytes configs had before the fields existed.
func TestGenerateClientConfigHash_BifrostURLAndAllowWritesAreUnambiguous(t *testing.T) {
	base := func() ClientConfig {
		return ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}
	}

	short := base()
	short.BifrostURL = schemas.NewSecretVar("https://gw.example.com/a")
	short.BifrostMCPAllowWrites = new(true)
	long := base()
	long.BifrostURL = schemas.NewSecretVar("https://gw.example.com/abifrostMCPAllowWrites:true")
	shortHash, err := short.GenerateClientConfigHash()
	require.NoError(t, err)
	longHash, err := long.GenerateClientConfigHash()
	require.NoError(t, err)
	require.NotEqual(t, shortHash, longHash, "a URL ending in the next field's text must not hash like a shorter URL with that field set")

	unset := base()
	unsetHash, err := unset.GenerateClientConfigHash()
	require.NoError(t, err)
	require.Equal(t, "66ee28323ac8b742b63ca063f251b2f585209a32980345cf26dd0b81298ddf4c", unsetHash, "both unset keeps the hash configs had before the fields existed")
}

// browser_base_url changes the hash only when set, so a config.json edit to it
// reaches the stored config while configs without it keep their hash, and an
// issuer ending in the browser field's text cannot hash like that field set.
func TestGenerateClientConfigHash_OAuth2BrowserBaseURL(t *testing.T) {
	hashOf := func(issuer string, browser *schemas.SecretVar) string {
		c := ClientConfig{OAuth2ServerConfig: &tables.OAuth2ServerConfig{IssuerURL: schemas.NewSecretVar(issuer), BrowserBaseURL: browser}}
		h, err := c.GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}
	hashWith := func(browser *schemas.SecretVar) string { return hashOf("https://tunnel.example.com", browser) }
	unset := hashWith(nil)
	require.Equal(t, unset, hashWith(schemas.NewSecretVar("")), "an empty value hashes like no value")
	set := hashWith(schemas.NewSecretVar("https://bifrost.corp.example.com"))
	require.NotEqual(t, unset, set)
	require.NotEqual(t, set, hashWith(schemas.NewSecretVar("https://other.corp.example.com")))
	require.NotEqual(t,
		hashOf("https://issuer.example/oauth2BrowserBaseURL:27:val:https://browser.example", nil),
		hashOf("https://issuer.example/", schemas.NewSecretVar("https://browser.example")))
}

// additional_issuer_urls changes the hash only when set, and the order and
// value of each entry count.
func TestGenerateClientConfigHash_OAuth2AdditionalIssuers(t *testing.T) {
	hashWith := func(issuers ...string) string {
		oc := &tables.OAuth2ServerConfig{IssuerURL: schemas.NewSecretVar("https://corp.example.com")}
		for _, i := range issuers {
			oc.AdditionalIssuerURLs = append(oc.AdditionalIssuerURLs, schemas.NewSecretVar(i))
		}
		h, err := (&ClientConfig{OAuth2ServerConfig: oc}).GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}
	unset := hashWith()
	one := hashWith("https://a.example.com")
	require.NotEqual(t, unset, one)
	require.NotEqual(t, one, hashWith("https://b.example.com"))
	require.NotEqual(t, hashWith("https://a.example.com", "https://b.example.com"), hashWith("https://b.example.com", "https://a.example.com"))

	// A primary ending in an entry's text must not hash like that entry configured.
	absorbed, err := (&ClientConfig{OAuth2ServerConfig: &tables.OAuth2ServerConfig{
		IssuerURL: schemas.NewSecretVar("https://corp.example.com/oauth2AdditionalIssuerURL:25:val:https://a.example.com"),
	}}).GenerateClientConfigHash()
	require.NoError(t, err)
	framed, err := (&ClientConfig{OAuth2ServerConfig: &tables.OAuth2ServerConfig{
		IssuerURL:            schemas.NewSecretVar("https://corp.example.com/"),
		AdditionalIssuerURLs: []*schemas.SecretVar{schemas.NewSecretVar("https://a.example.com")},
	}}).GenerateClientConfigHash()
	require.NoError(t, err)
	require.NotEqual(t, absorbed, framed)
}

// The entity access profile mode is part of what decides whether a changed config.json replaces the
// stored client config: intersect must change the hash, while unset and an explicit union must hash
// the same,
// so an upgrade that starts writing the default does not churn every deployment's hash.
func TestGenerateClientConfigHashCoversEntityAccessProfileMode(t *testing.T) {
	hash := func(mode tables.EntityAccessProfileMode) string {
		t.Helper()
		h, err := (&ClientConfig{EntityAccessProfileMode: mode}).GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}
	unset := hash("")
	require.Equal(t, unset, hash(tables.EntityAccessProfileModeUnion), "union is the default and hashes as unset")
	require.NotEqual(t, unset, hash(tables.EntityAccessProfileModeIntersect), "intersect is a change")
}

func TestGenerateClientConfigHashCoversDisableBifrostUserAgent(t *testing.T) {
	hash := func(disabled bool) string {
		t.Helper()
		h, err := (&ClientConfig{DisableBifrostUserAgent: disabled}).GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}
	// The default leaves the hash of an existing config unchanged on upgrade.
	unset, err := (&ClientConfig{}).GenerateClientConfigHash()
	require.NoError(t, err)
	require.Equal(t, unset, hash(false), "on is the default and hashes as unset")
	require.NotEqual(t, unset, hash(true), "turning it off is a change")
}

func TestClientConfigUnmarshal_DisableBifrostUserAgent(t *testing.T) {
	var omitted ClientConfig
	require.NoError(t, json.Unmarshal([]byte(`{}`), &omitted))
	require.False(t, omitted.DisableBifrostUserAgent, "an omitted field keeps the User-Agent on")

	var off ClientConfig
	require.NoError(t, json.Unmarshal([]byte(`{"disable_bifrost_user_agent": true}`), &off))
	require.True(t, off.DisableBifrostUserAgent)
}

func TestUpdateClientConfig_ObjectStorageTagsRoundTrip(t *testing.T) {
	t.Setenv("BIFROST_TEST_TAG_ENV", "prod")
	store := setupRDBTestStore(t)
	ctx := context.Background()

	var tags tables.ObjectStorageTags
	require.NoError(t, json.Unmarshal([]byte(`{
		"logs": [{"key": "provider", "field": "provider"}, {"key": "env", "value": "env.BIFROST_TEST_TAG_ENV"}],
		"mcp_logs": []
	}`), &tags))
	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{ObjectStorageTags: tags}))

	got, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.Len(t, got.ObjectStorageTags["logs"], 2)
	assert.Equal(t, "provider", got.ObjectStorageTags["logs"][0].Field)
	env := got.ObjectStorageTags["logs"][1].Value
	require.NotNil(t, env)
	assert.True(t, env.IsFromEnv())
	assert.Equal(t, "env.BIFROST_TEST_TAG_ENV", env.GetRawRef())
	assert.Equal(t, "prod", env.GetValue())
	mcp, ok := got.ObjectStorageTags["mcp_logs"]
	assert.True(t, ok, "an empty table must survive the round trip, it means no tags")
	assert.Empty(t, mcp)
}

func TestUpdateClientConfig_ObjectStorageTagsStoresEnvReferenceNotValue(t *testing.T) {
	t.Setenv("BIFROST_TEST_TAG_ENV", "resolved-env-value")
	store := setupRDBTestStore(t)
	ctx := context.Background()
	tags := tables.ObjectStorageTags{"logs": {
		{Key: "env", Value: schemas.NewSecretVar("env.BIFROST_TEST_TAG_ENV")},
		{Key: "team", Value: schemas.NewSecretVar("platform")},
	}}
	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{ObjectStorageTags: tags}))

	var row tables.TableClientConfig
	require.NoError(t, store.DB().WithContext(ctx).First(&row).Error)
	assert.NotContains(t, row.ObjectStorageTagsJSON, "resolved-env-value", "the env var's value never reaches the database")
	assert.Contains(t, row.ObjectStorageTagsJSON, "env.BIFROST_TEST_TAG_ENV")
	assert.Contains(t, row.ObjectStorageTagsJSON, "platform", "a literal value is stored as written")

	got, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.Len(t, got.ObjectStorageTags["logs"], 2)
	assert.Equal(t, "resolved-env-value", got.ObjectStorageTags["logs"][0].Value.GetValue(), "the reference resolves again on read")
	assert.Equal(t, "platform", got.ObjectStorageTags["logs"][1].Value.GetValue())
}

// A literal that happens to look like a reference stays a literal across the round trip: storing it as a
// bare string would make the reader resolve it as an env var.
func TestUpdateClientConfig_ObjectStorageTagsLiteralThatLooksLikeAReferenceStaysLiteral(t *testing.T) {
	t.Setenv("production", "resolved-from-env")
	store := setupRDBTestStore(t)
	ctx := context.Background()
	literal := &schemas.SecretVar{Val: "env.production", SecretType: schemas.SecretTypePlainText}
	tags := tables.ObjectStorageTags{"logs": {{Key: "env", Value: literal}}}
	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{ObjectStorageTags: tags}))

	got, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.Len(t, got.ObjectStorageTags["logs"], 1)
	value := got.ObjectStorageTags["logs"][0].Value
	require.NotNil(t, value)
	assert.False(t, value.IsFromSecret(), "a literal is read back as a literal")
	assert.Equal(t, "env.production", value.GetValue())

	// The usual shapes keep their compact storage form.
	plain := tables.ObjectStorageTags{"logs": {{Key: "team", Value: schemas.NewSecretVar("platform")}, {Key: "e", Value: schemas.NewSecretVar("env.BIFROST_TEST_TAG_UNSET")}}}
	stored, err := plain.StorageJSON()
	require.NoError(t, err)
	assert.JSONEq(t, `{"logs":[{"key":"team","value":"platform"},{"key":"e","value":"env.BIFROST_TEST_TAG_UNSET"}]}`, stored)
}

func TestUpdateClientConfig_ObjectStorageTagsUnsetStaysNil(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{}))
	got, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Nil(t, got.ObjectStorageTags)
}

func TestClientConfigRedacted_MasksEnvTagValues(t *testing.T) {
	t.Setenv("BIFROST_TEST_TAG_ENV", "prod")
	cfg := ClientConfig{ObjectStorageTags: tables.ObjectStorageTags{"logs": {
		{Key: "env", Value: schemas.NewSecretVar("env.BIFROST_TEST_TAG_ENV")},
		{Key: "team", Value: schemas.NewSecretVar("platform")},
	}}}
	out := cfg.Redacted()
	assert.NotEqual(t, "prod", out.ObjectStorageTags["logs"][0].Value.GetValue())
	assert.Equal(t, "env.BIFROST_TEST_TAG_ENV", out.ObjectStorageTags["logs"][0].Value.GetRawRef())
	assert.Equal(t, "platform", out.ObjectStorageTags["logs"][1].Value.GetValue())
	assert.Equal(t, "prod", cfg.ObjectStorageTags["logs"][0].Value.GetValue(), "redaction must not touch the original")
}

func TestClientConfigHash_ObjectStorageTags(t *testing.T) {
	base, err := (&ClientConfig{}).GenerateClientConfigHash()
	require.NoError(t, err)

	t.Setenv("BIFROST_TEST_TAG_ENV", "prod")
	withEnv := &ClientConfig{ObjectStorageTags: tables.ObjectStorageTags{"logs": {{Key: "env", Value: schemas.NewSecretVar("env.BIFROST_TEST_TAG_ENV")}}}}
	h1, err := withEnv.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, base, h1)

	t.Setenv("BIFROST_TEST_TAG_ENV", "staging")
	withEnv2 := &ClientConfig{ObjectStorageTags: tables.ObjectStorageTags{"logs": {{Key: "env", Value: schemas.NewSecretVar("env.BIFROST_TEST_TAG_ENV")}}}}
	h2, err := withEnv2.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.Equal(t, h1, h2, "the hash follows the env ref, not its value")
}

// cachedReadHashLimit is a rate limit with every hashed field set.
func cachedReadHashLimit() tables.TableRateLimit {
	tokens, requests := int64(5000), int64(50)
	tokenWindow, requestWindow := "1h", "1d"
	return tables.TableRateLimit{
		ID:                   "rl-hash",
		TokenMaxLimit:        &tokens,
		TokenResetDuration:   &tokenWindow,
		RequestMaxLimit:      &requests,
		RequestResetDuration: &requestWindow,
	}
}

// TestGenerateRateLimitHashIsStable pins the rate limit hash formula. The expected value is fixed: a
// change to it means every rate limit stored with the old hash re-syncs from config.json on the next
// start, overwriting its dashboard edits, so it must be deliberate.
func TestGenerateRateLimitHashIsStable(t *testing.T) {
	got, err := GenerateRateLimitHash(cachedReadHashLimit())
	require.NoError(t, err)
	require.Equal(t, "d51c5aed45a0b2bc8c48e613f6d334ee44d0d74c7dfec8eb589a889626f7f6a7", got)
}

// TestGenerateRateLimitHashCoversExcludeCachedReadTokens: leaving cached reads out of a limit is a
// config change, so it moves the hash; a limit that leaves the flag off hashes as it always has.
func TestGenerateRateLimitHashCoversExcludeCachedReadTokens(t *testing.T) {
	plain, err := GenerateRateLimitHash(cachedReadHashLimit())
	require.NoError(t, err)

	excluded := cachedReadHashLimit()
	excluded.ExcludeCachedReadTokens = true
	flagged, err := GenerateRateLimitHash(excluded)
	require.NoError(t, err)
	require.NotEqual(t, plain, flagged, "turning the flag on is a change")

	excluded.ExcludeCachedReadTokens = false
	cleared, err := GenerateRateLimitHash(excluded)
	require.NoError(t, err)
	require.Equal(t, plain, cleared, "the flag off hashes exactly as a limit without it")
}

// TestRateLimitFromConfigJSONWithoutTheCachedReadFlagKeepsItsHash pins how a config.json rate limit
// written before exclude_cached_read_tokens existed loads: it decodes as counting cached reads and
// hashes to the value every earlier build stored, so the next start finds it unchanged and does not
// overwrite edits made since.
func TestRateLimitFromConfigJSONWithoutTheCachedReadFlagKeepsItsHash(t *testing.T) {
	var rl tables.TableRateLimit
	require.NoError(t, json.Unmarshal([]byte(`{"id":"rl-hash","token_max_limit":5000,"token_reset_duration":"1h","request_max_limit":50,"request_reset_duration":"1d"}`), &rl))
	require.False(t, rl.ExcludeCachedReadTokens, "an old limit counts cached reads")
	got, err := GenerateRateLimitHash(rl)
	require.NoError(t, err)
	require.Equal(t, "d51c5aed45a0b2bc8c48e613f6d334ee44d0d74c7dfec8eb589a889626f7f6a7", got)
}

// legacyRateLimitDigest restates the hashing contract from before request limits
// existed, independently of the implementation: an unowned shared-scope rate limit
// must keep this digest, or every deployment would resync its rate limits on upgrade.
func legacyRateLimitDigest(t *testing.T, rl tables.TableRateLimit) string {
	t.Helper()
	h := sha256.New()
	h.Write([]byte(rl.ID))
	if rl.TokenMaxLimit != nil {
		data, err := sonic.Marshal(*rl.TokenMaxLimit)
		require.NoError(t, err)
		h.Write(data)
	}
	if rl.TokenResetDuration != nil {
		h.Write([]byte(*rl.TokenResetDuration))
	}
	if rl.RequestMaxLimit != nil {
		data, err := sonic.Marshal(*rl.RequestMaxLimit)
		require.NoError(t, err)
		h.Write(data)
	}
	if rl.RequestResetDuration != nil {
		h.Write([]byte(*rl.RequestResetDuration))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestGenerateRateLimitHashRequestLimits(t *testing.T) {
	hash := func(rl tables.TableRateLimit) string {
		t.Helper()
		h, err := GenerateRateLimitHash(rl)
		require.NoError(t, err)
		return h
	}
	combined := tables.TableRateLimit{ID: "rl-1", TokenMaxLimit: schemas.Ptr(int64(1000)), TokenResetDuration: schemas.Ptr("1h"), RequestMaxLimit: schemas.Ptr(int64(10)), RequestResetDuration: schemas.Ptr("1m")}
	require.Equal(t, legacyRateLimitDigest(t, combined), hash(combined), "an unowned rate limit keeps its digest")
	explicitShared := combined
	explicitShared.Scope = tables.LimitScopeShared
	require.Equal(t, hash(combined), hash(explicitShared), "an explicit shared scope hashes like an empty one")

	owner := "mc-1"
	rule := tables.TableRateLimit{ID: "rule-1", RequestMaxLimit: schemas.Ptr(int64(10)), RequestResetDuration: schemas.Ptr("1m")}
	unowned := hash(rule)
	rule.ModelConfigID = &owner
	owned := hash(rule)
	require.NotEqual(t, unowned, owned, "the owner is part of the hash")
	asTeam := rule
	asTeam.ModelConfigID = nil
	asTeam.TeamID = &owner
	require.NotEqual(t, owned, hash(asTeam), "the owner kind is part of the hash")
	asCustomer := rule
	asCustomer.ModelConfigID = nil
	asCustomer.CustomerID = &owner
	require.NotEqual(t, owned, hash(asCustomer), "a customer owner is part of the hash")
	// Each owner's ID is hashed: two rules that differ only in that owner's ID hash apart.
	for kind, setOwner := range map[string]func(*tables.TableRateLimit, string){
		"model config": func(rl *tables.TableRateLimit, id string) { rl.ModelConfigID = &id },
		"team":         func(rl *tables.TableRateLimit, id string) { rl.TeamID = &id },
		"customer":     func(rl *tables.TableRateLimit, id string) { rl.CustomerID = &id },
	} {
		first := tables.TableRateLimit{ID: "rule-1", RequestMaxLimit: schemas.Ptr(int64(10)), RequestResetDuration: schemas.Ptr("1m")}
		second := first
		setOwner(&first, "owner-1")
		setOwner(&second, "owner-2")
		require.NotEqual(t, hash(first), hash(second), "the %s ID is part of the hash", kind)
	}
	rule.Scope = tables.LimitScopeMCP
	require.NotEqual(t, owned, hash(rule), "a non-default scope is part of the hash")
}
