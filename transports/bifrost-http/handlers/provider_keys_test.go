package handlers

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

func TestProviderKeyReadRedactsNestedSecrets(t *testing.T) {
	const canary = "synthetic-provider-key-secret-canary-0123456789"
	const ref = "env.BIFROST_PROVIDER_KEY_REDACTION_TEST"
	t.Setenv("BIFROST_PROVIDER_KEY_REDACTION_TEST", canary)
	secret := func() *schemas.SecretVar { return schemas.NewSecretVar(ref) }
	for _, provider := range []schemas.ModelProvider{schemas.Bedrock, schemas.BedrockMantle} {
		t.Run(string(provider), func(t *testing.T) {
			key := schemas.Key{
				ID: "redaction-key", Name: "redaction-key", Value: *secret(),
				Aliases: schemas.KeyAliases{"test": {ModelID: "model", Region: secret(), ProjectID: secret()}},
			}
			if provider == schemas.Bedrock {
				key.BedrockKeyConfig = &schemas.BedrockKeyConfig{
					ProjectID: secret(), Endpoints: &schemas.BedrockEndpoints{Runtime: secret()},
				}
			} else {
				key.BedrockMantleKeyConfig = &schemas.BedrockMantleKeyConfig{
					ProjectID: secret(), Endpoints: &schemas.BedrockEndpoints{Runtime: secret()},
				}
			}
			cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
				provider: {},
			}, map[schemas.ModelProvider][]schemas.Key{
				provider: {key},
			})
			memory := &ProviderHandler{config: cfg}
			database := &ProviderHandler{config: cfg, configStore: cfg.ConfigStore}
			for name, handler := range map[string]func(*fasthttp.RequestCtx){
				"get": memory.getProviderKey, "list": memory.listProviderKeys,
				"get from the database": database.getProviderKey, "list from the database": database.listProviderKeys,
			} {
				t.Run(name, func(t *testing.T) {
					ctx := newTestRequestCtx("")
					ctx.SetUserValue("provider", string(provider))
					ctx.SetUserValue("key_id", key.ID)
					handler(ctx)
					body := string(ctx.Response.Body())
					if ctx.Response.StatusCode() != fasthttp.StatusOK {
						t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), body)
					}
					if strings.Contains(body, canary) {
						t.Fatalf("resolved secret leaked: %s", body)
					}
					// All five populated fields (including the credential control)
					// must be present, resolved, masked, and retain their references.
					if strings.Count(body, ref) != 5 || strings.Count(body, secret().Redacted().GetValue()) != 5 {
						t.Fatalf("missing masked values or references: %s", body)
					}
					// The live record the handler served, not the fixture it was seeded from:
					// redacting the response must leave the record's secrets resolved.
					live, ok := cfg.LiveStore.Collections.ProviderKeys.Get(key.ID)
					if !ok {
						t.Fatalf("live record %s missing", key.ID)
					}
					if live.Key.Aliases["test"].Region.GetValue() != canary {
						t.Fatal("reading a key modified the live secret")
					}
				})
			}
		})
	}
}

// TestUpdateProviderKey_MergesOntoTheStoredKey pins that a key update fills the fields its body
// leaves out from the key as stored, not from the live record: a value written elsewhere that this
// node has not re-read yet is kept, and memory then holds the row as written.
func TestUpdateProviderKey_MergesOntoTheStoredKey(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	ctx := context.Background()

	key := schemas.Key{ID: "k1", Name: "first", Value: *schemas.NewSecretVar("sk-memory"), Models: schemas.WhiteList{"*"}, Weight: 1}
	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: {key}})
	// Written elsewhere: this node's live record still holds the old value.
	key.Value = *schemas.NewSecretVar("sk-database")
	if err := cfg.ConfigStore.UpdateProviderKey(ctx, schemas.OpenAI, "k1", key); err != nil {
		t.Fatalf("writing the key elsewhere: %v", err)
	}
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: &mockProviderManager{}})
	attachBifrostClient(t, cfg)

	reqCtx := newTestRequestCtx(`{"name":"first","weight":3}`)
	reqCtx.SetUserValue("provider", string(schemas.OpenAI))
	reqCtx.SetUserValue("key_id", "k1")
	h.updateProviderKey(reqCtx)
	if reqCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("status got %d, want 200; body=%s", reqCtx.Response.StatusCode(), reqCtx.Response.Body())
	}

	stored, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.OpenAI, "k1")
	if err != nil {
		t.Fatalf("reading the key: %v", err)
	}
	if stored.Value.GetValue() != "sk-database" || stored.Weight == nil || *stored.Weight != 3 {
		t.Fatalf("stored key got value %q weight %v, want the stored value kept and weight 3", stored.Value.GetValue(), stored.Weight)
	}
	rec, ok := cfg.LiveStore.Collections.ProviderKeys.Get("k1")
	if !ok || rec.Key.Value.GetValue() != "sk-database" || rec.Key.Weight != 3 {
		t.Fatalf("memory got %+v, want the row as written", rec)
	}
}

// keyRouteRequest runs one key route for provider, and for keyID when it is set, and returns the
// request context holding the response.
func keyRouteRequest(handler func(*fasthttp.RequestCtx), provider schemas.ModelProvider, keyID string) *fasthttp.RequestCtx {
	ctx := newTestRequestCtx("")
	ctx.SetUserValue("provider", string(provider))
	if keyID != "" {
		ctx.SetUserValue("key_id", keyID)
	}
	handler(ctx)
	return ctx
}

// TestProviderKeyReads_AnswerWhatIsSaved pins where the key routes read keys. With a config store
// they read the database: a key saved but never loaded into memory, as after a failed reload, is
// listed after the older key by the provider's key list and by /api/keys, is returned by GET, and
// grants models in the model list's key filter. Without one they read memory.
func TestProviderKeyReads_AnswerWhatIsSaved(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	first := schemas.Key{ID: "k1", Name: "first", Value: *schemas.NewSecretVar("sk-1"), Models: schemas.WhiteList{"*"}, Weight: 1}
	saved := schemas.Key{ID: "k2", Name: "second", Value: *schemas.NewSecretVar("sk-2"), Models: schemas.WhiteList{"*"}, Weight: 1}
	models := &mockProviderManager{filtered: map[schemas.ModelProvider][]string{schemas.OpenAI: {"gpt-4o"}}}

	withStore := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: {first}})
	if err := withStore.ConfigStore.CreateProviderKey(context.Background(), schemas.OpenAI, saved); err != nil {
		t.Fatalf("saving the key: %v", err)
	}
	if _, ok := withStore.LiveStore.Collections.ProviderKeys.Get("k2"); ok {
		t.Fatal("precondition: memory must not hold the saved key")
	}
	fileOnly := libtest.FileOnly(t, &lib.Config{}, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: {first, saved}})

	for name, h := range map[string]*ProviderHandler{
		"database": {config: withStore, configStore: withStore.ConfigStore, manager: models},
		"memory":   {config: fileOnly, manager: models},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := keyRouteRequest(h.listProviderKeys, schemas.OpenAI, "")
			var list ListProviderKeysResponse
			if err := sonic.Unmarshal(ctx.Response.Body(), &list); err != nil || ctx.Response.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("list: status %d, err %v, body %s", ctx.Response.StatusCode(), err, ctx.Response.Body())
			}
			if list.Total != 2 || list.Keys[0].ID != "k1" || list.Keys[1].ID != "k2" {
				t.Fatalf("list got %+v, want k1 then k2", list.Keys)
			}

			ctx = keyRouteRequest(h.getProviderKey, schemas.OpenAI, "k2")
			if ctx.Response.StatusCode() != fasthttp.StatusOK || !strings.Contains(string(ctx.Response.Body()), `"second"`) {
				t.Fatalf("get: status %d, body %s", ctx.Response.StatusCode(), ctx.Response.Body())
			}
			for _, body := range []string{string(ctx.Response.Body()), fmt.Sprint(list.Keys)} {
				if strings.Contains(body, "sk-2") {
					t.Fatalf("a key read must be redacted: %s", body)
				}
			}

			ctx = keyRouteRequest(h.listKeys, schemas.OpenAI, "")
			var all []struct {
				KeyID string `json:"key_id"`
			}
			if err := sonic.Unmarshal(ctx.Response.Body(), &all); err != nil || len(all) != 2 || all[0].KeyID != "k1" || all[1].KeyID != "k2" {
				t.Fatalf("/api/keys: status %d, err %v, body %s", ctx.Response.StatusCode(), err, ctx.Response.Body())
			}

			listed, _, err := h.listManagementModels(context.Background(), modelListQuery{Provider: schemas.OpenAI, KeyIDs: []string{"k2"}})
			if err != nil || len(listed) != 1 || !slices.Equal(listed[0].AccessibleByKeys, []string{"k2"}) {
				t.Fatalf("model list by key got %+v, %v; want gpt-4o granted by k2", listed, err)
			}
		})
	}
}

// TestProviderKeyReads_AnswerServerErrorWhenTheDatabaseFails pins that a key route whose database
// read fails answers 500, as the provider routes do, instead of falling back to memory.
func TestProviderKeyReads_AnswerServerErrorWhenTheDatabaseFails(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {},
	}, map[schemas.ModelProvider][]schemas.Key{
		schemas.OpenAI: {{ID: "k1", Name: "first", Value: *schemas.NewSecretVar("sk-1"), Models: schemas.WhiteList{"*"}, Weight: 1}},
	})
	h := withLiveProviders(&ProviderHandler{config: cfg, configStore: cfg.ConfigStore, manager: &mockProviderManager{
		filtered: map[schemas.ModelProvider][]string{schemas.OpenAI: {"gpt-4o"}},
	}})
	sqlDB, err := cfg.ConfigStore.DB().DB()
	if err != nil {
		t.Fatalf("database handle: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("closing the database: %v", err)
	}

	for name, handler := range map[string]func(*fasthttp.RequestCtx){
		"list": h.listProviderKeys, "get": h.getProviderKey, "all keys": h.listKeys,
	} {
		if ctx := keyRouteRequest(handler, schemas.OpenAI, "k1"); ctx.Response.StatusCode() != fasthttp.StatusInternalServerError {
			t.Fatalf("%s: status %d, want 500; body %s", name, ctx.Response.StatusCode(), ctx.Response.Body())
		}
	}
	if _, _, err := h.listManagementModels(context.Background(), modelListQuery{Provider: schemas.OpenAI, KeyIDs: []string{"k1"}}); err == nil {
		t.Fatal("model list by key: want the read error")
	}
}

// TestMergeUpdatedKey_Value locks in the invariant that a masked key preview can
// never be persisted as the real key value. The provider keys API renders keys
// redacted on GET; when a client echoes that placeholder back on update, the
// stored credential must be preserved. This is the write-side guard for
// issue #4353 (a masked "*"-laden preview leaking into the config store and
// later breaking JSON re-parsing on governance reload).
func TestMergeUpdatedKey_Value(t *testing.T) {
	h := &ProviderHandler{}
	merge := func(oldRaw, update schemas.Key) schemas.Key {
		t.Helper()
		merged, err := h.mergeUpdatedKey(oldRaw, update)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		return merged
	}

	const rawValue = "sk-realkey1234567890abcdefghij"

	newRaw := func() schemas.Key {
		return schemas.Key{ID: "key-1", Value: *schemas.NewSecretVar(rawValue)}
	}
	redactedOf := func(raw schemas.Key) schemas.Key {
		return schemas.Key{ID: "key-1", Value: *raw.Value.Redacted()}
	}

	t.Run("echoed current redaction preserves stored value", func(t *testing.T) {
		oldRaw := newRaw()
		oldRedacted := redactedOf(oldRaw)
		// Client sends back exactly what GET rendered.
		update := schemas.Key{ID: "key-1", Value: oldRedacted.Value}

		merged := merge(oldRaw, update)
		if merged.Value.GetValue() != rawValue {
			t.Fatalf("expected stored raw value preserved, got %q", merged.Value.GetValue())
		}
	})

	t.Run("mismatched mask still preserves stored value", func(t *testing.T) {
		// A redacted preview whose bytes differ from the server's current
		// redaction (e.g. a stale render, a different asterisk count, or a
		// preview from another replica). The old exact-match guard let this
		// through and persisted the mask; the fix must still preserve.
		oldRaw := newRaw()
		oldRedacted := redactedOf(oldRaw)
		mismatched := "diff" + strings.Repeat("*", 24) + "XYZW" // redacted-shaped, != oldRedacted
		if !schemas.NewSecretVar(mismatched).IsRedacted() {
			t.Fatalf("test setup: %q is not recognized as redacted", mismatched)
		}
		if mismatched == oldRedacted.Value.GetValue() {
			t.Fatalf("test setup: mismatched mask unexpectedly equals current redaction")
		}
		update := schemas.Key{ID: "key-1", Value: *schemas.NewSecretVar(mismatched)}

		merged := merge(oldRaw, update)
		if merged.Value.GetValue() != rawValue {
			t.Fatalf("masked preview must not be persisted; expected %q, got %q", rawValue, merged.Value.GetValue())
		}
		if strings.Contains(merged.Value.GetValue(), "*") {
			t.Fatalf("merged value still contains mask characters: %q", merged.Value.GetValue())
		}
	})

	t.Run("genuine new plaintext value is applied", func(t *testing.T) {
		oldRaw := newRaw()
		const newValue = "sk-brandnewkey0987654321zyxwvu"
		update := schemas.Key{ID: "key-1", Value: *schemas.NewSecretVar(newValue)}

		merged := merge(oldRaw, update)
		if merged.Value.GetValue() != newValue {
			t.Fatalf("expected new plaintext value applied, got %q", merged.Value.GetValue())
		}
	})

	t.Run("genuine env ref is applied not preserved", func(t *testing.T) {
		oldRaw := newRaw()
		// env refs report IsRedacted() but are an intentional change.
		update := schemas.Key{ID: "key-1", Value: *schemas.NewSecretVar("env.SOME_NEW_KEY")}

		merged := merge(oldRaw, update)
		if !merged.Value.IsFromEnv() || merged.Value.GetRawRef() != "env.SOME_NEW_KEY" {
			t.Fatalf("expected env ref applied, got ref=%q fromEnv=%v", merged.Value.GetRawRef(), merged.Value.IsFromEnv())
		}
		if merged.Value.GetValue() == rawValue {
			t.Fatalf("stored raw value leaked into an env-ref update")
		}
	})

	t.Run("empty value is not treated as redacted", func(t *testing.T) {
		// Empty non-secret values must stay empty so the downstream
		// "must not be empty" validation still fires. The merge must not
		// silently resurrect the stored value here.
		oldRaw := newRaw()
		update := schemas.Key{ID: "key-1", Value: *schemas.NewSecretVar("")}

		merged := merge(oldRaw, update)
		if merged.Value.GetValue() != "" {
			t.Fatalf("expected empty value preserved for validation, got %q", merged.Value.GetValue())
		}
	})
}

// TestMergeUpdatedKey_Name locks in the invariant that a PUT update omitting
// name must not clear the stored one. config_keys.name carries a global unique
// index, so silently clearing it lets the first such update claim "" and wedge
// every later name-omitting update behind a 409 (observed in a downstream
// production deployment: a single edit that omitted name broke every
// subsequent key edit going through this path).
// A key update replaces the key whole, as it does for every other flag on it: the decision the
// update carries is the one stored, and an update that omits it clears the key back to inherit.
// Decoded the way the handler decodes the body, so the wire name is pinned too.
func TestMergeUpdatedKey_ContentLogging(t *testing.T) {
	h := &ProviderHandler{}
	stored := schemas.Key{ID: "key-1", Value: *schemas.NewSecretVar("sk-realkey1234567890abcdefghij"), DisableContentLogging: new(true)}
	for _, tc := range []struct {
		name string
		body string
		want *bool
	}{
		{name: "false forces content on", body: `{"id":"key-1","disable_content_logging":false}`, want: new(false)},
		{name: "true forces content off", body: `{"id":"key-1","disable_content_logging":true}`, want: new(true)},
		{name: "omitted inherits", body: `{"id":"key-1"}`, want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var update schemas.Key
			if err := sonic.Unmarshal([]byte(tc.body), &update); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			merged, err := h.mergeUpdatedKey(stored, update)
			if err != nil {
				t.Fatalf("mergeUpdatedKey returned error: %v", err)
			}
			if (merged.DisableContentLogging == nil) != (tc.want == nil) ||
				(tc.want != nil && *merged.DisableContentLogging != *tc.want) {
				t.Fatalf("DisableContentLogging = %v, want %v", merged.DisableContentLogging, tc.want)
			}
		})
	}
}

func TestMergeUpdatedKey_Name(t *testing.T) {
	h := &ProviderHandler{}
	merge := func(oldRaw, update schemas.Key) schemas.Key {
		t.Helper()
		merged, err := h.mergeUpdatedKey(oldRaw, update)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		return merged
	}

	t.Run("name omitted from update preserves stored name", func(t *testing.T) {
		oldRaw := schemas.Key{ID: "key-1", Name: "prod-openai-key", Value: *schemas.NewSecretVar("sk-realkey1234567890abcdefghij")}
		update := schemas.Key{ID: "key-1", Value: oldRaw.Value} // client PUT body has no "name" field

		merged := merge(oldRaw, update)
		if merged.Name != "prod-openai-key" {
			t.Fatalf("expected stored name preserved, got %q", merged.Name)
		}
	})

	t.Run("explicit new name is applied", func(t *testing.T) {
		oldRaw := schemas.Key{ID: "key-1", Name: "prod-openai-key", Value: *schemas.NewSecretVar("sk-realkey1234567890abcdefghij")}
		update := schemas.Key{ID: "key-1", Name: "renamed-key", Value: oldRaw.Value}

		merged := merge(oldRaw, update)
		if merged.Name != "renamed-key" {
			t.Fatalf("expected new name applied, got %q", merged.Name)
		}
	})
}

// TestDecodeKeyUpdate_PartialBody covers issue #7572: a PUT that names only
// some fields must leave the others as stored. Omitted fields used to decode to
// zero values, so a body carrying only models emptied the key's value and set
// its weight to 0, and the update still returned 200.
func TestDecodeKeyUpdate_PartialBody(t *testing.T) {
	h := &ProviderHandler{}
	const rawValue = "sk-sglrealkey1234567890abcdefghij"
	stored := func() schemas.Key {
		return schemas.Key{
			ID:                "key-1",
			Name:              "sgl-key",
			Value:             *schemas.NewSecretVar(rawValue),
			Models:            schemas.WhiteList{"old-model"},
			BlacklistedModels: schemas.BlackList{"blocked-model"},
			Weight:            1,
			SGLKeyConfig:      &schemas.SGLKeyConfig{URL: *schemas.NewSecretVar("http://old:30000")},
			Enabled:           schemas.Ptr(false),
			UseForBatchAPI:    schemas.Ptr(true),
			ServiceTier:       schemas.Ptr(schemas.BifrostServiceTierPriority),
			Description:       "primary",
		}
	}
	update := func(t *testing.T, body string) schemas.Key {
		t.Helper()
		oldRaw := stored()
		updateKey, err := decodeKeyUpdate([]byte(body), oldRaw)
		if err != nil {
			t.Fatalf("decodeKeyUpdate returned error: %v", err)
		}
		updateKey.ID = oldRaw.ID
		merged, err := h.mergeUpdatedKey(oldRaw, updateKey)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		return merged
	}

	t.Run("omitted fields keep their stored values", func(t *testing.T) {
		merged := update(t, `{"models":["m1","m2"],"sgl_key_config":{"url":"http://new:30000"}}`)
		if merged.Value.GetValue() != rawValue {
			t.Fatalf("value: got %q, want the stored value", merged.Value.GetValue())
		}
		if merged.Weight != 1 {
			t.Fatalf("weight: got %v, want 1", merged.Weight)
		}
		if len(merged.BlacklistedModels) != 1 || merged.BlacklistedModels[0] != "blocked-model" {
			t.Fatalf("blacklisted_models: got %v, want [blocked-model]", merged.BlacklistedModels)
		}
		if merged.Enabled == nil || *merged.Enabled {
			t.Fatalf("enabled: got %v, want the stored false", merged.Enabled)
		}
		if merged.UseForBatchAPI == nil || !*merged.UseForBatchAPI {
			t.Fatalf("use_for_batch_api: got %v, want the stored true", merged.UseForBatchAPI)
		}
		if merged.Description != "primary" {
			t.Fatalf("description: got %q, want primary", merged.Description)
		}
		if merged.ServiceTier == nil || *merged.ServiceTier != schemas.BifrostServiceTierPriority {
			t.Fatalf("service_tier: got %v, want the stored priority", merged.ServiceTier)
		}
		// The fields that were sent still apply.
		if len(merged.Models) != 2 || merged.Models[0] != "m1" {
			t.Fatalf("models: got %v, want [m1 m2]", merged.Models)
		}
		if merged.SGLKeyConfig == nil || merged.SGLKeyConfig.URL.GetValue() != "http://new:30000" {
			t.Fatalf("sgl_key_config.url: got %+v, want http://new:30000", merged.SGLKeyConfig)
		}
	})

	t.Run("an omitted provider config is kept", func(t *testing.T) {
		merged := update(t, `{"weight":2}`)
		if merged.SGLKeyConfig == nil || merged.SGLKeyConfig.URL.GetValue() != "http://old:30000" {
			t.Fatalf("sgl_key_config: got %+v, want the stored config", merged.SGLKeyConfig)
		}
		if merged.Weight != 2 {
			t.Fatalf("weight: got %v, want 2", merged.Weight)
		}
	})

	t.Run("fields sent explicitly empty are cleared", func(t *testing.T) {
		merged := update(t, `{"value":"","weight":0,"models":[],"description":"","sgl_key_config":null,"service_tier":null}`)
		if merged.Value.GetValue() != "" {
			t.Fatalf("value: got %q, want it cleared", merged.Value.GetValue())
		}
		if merged.Weight != 0 {
			t.Fatalf("weight: got %v, want 0", merged.Weight)
		}
		if len(merged.Models) != 0 {
			t.Fatalf("models: got %v, want empty", merged.Models)
		}
		if merged.Description != "" {
			t.Fatalf("description: got %q, want it cleared", merged.Description)
		}
		if merged.SGLKeyConfig != nil {
			t.Fatalf("sgl_key_config: got %+v, want nil", merged.SGLKeyConfig)
		}
		if merged.ServiceTier != nil {
			t.Fatalf("service_tier: got %v, want it cleared", *merged.ServiceTier)
		}
	})
}

func TestMergeUpdatedKey_ProviderConfigMaskedPreviews(t *testing.T) {
	h := &ProviderHandler{}
	merge := func(oldRaw, update schemas.Key) schemas.Key {
		t.Helper()
		merged, err := h.mergeUpdatedKey(oldRaw, update)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		return merged
	}
	secret := func(value string) schemas.SecretVar { return *schemas.NewSecretVar(value) }
	secretPtr := func(value string) *schemas.SecretVar { return schemas.NewSecretVar(value) }
	staleMaskValue := func(prefix, suffix string) string {
		return prefix + strings.Repeat("*", 24) + suffix
	}
	staleMask := func(prefix, suffix string) schemas.SecretVar {
		return secret(staleMaskValue(prefix, suffix))
	}

	oldRaw := schemas.Key{
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint:     secret("https://current.azure.example.com"),
			ClientSecret: secretPtr("azure-client-secret-current"),
		},
		VertexKeyConfig: &schemas.VertexKeyConfig{
			AuthCredentials: secret("vertex-auth-credentials-current"),
		},
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey:    secret("bedrock-access-key-current"),
			SessionToken: secretPtr("bedrock-session-token-current"),
		},
		BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{
			SecretKey: secret("mantle-secret-key-current"),
		},
		SageMakerKeyConfig: &schemas.SageMakerKeyConfig{
			AccessKey: secret("sagemaker-access-key-current"),
			SecretKey: secret("sagemaker-secret-key-current"),
			RoleARN:   secretPtr("arn:aws:iam::123456789012:role/sagemaker-current"),
		},
		VLLMKeyConfig:       &schemas.VLLMKeyConfig{URL: secret("https://current.vllm.example.com")},
		OllamaKeyConfig:     &schemas.OllamaKeyConfig{URL: secret("https://current.ollama.example.com")},
		SGLKeyConfig:        &schemas.SGLKeyConfig{URL: secret("https://current.sgl.example.com")},
		CloudflareKeyConfig: &schemas.CloudflareKeyConfig{AccountID: secret("0123456789abcdef0123456789abcdef")},
	}
	update := schemas.Key{
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint:     staleMask("azur", "0001"),
			ClientSecret: secretPtr(staleMaskValue("azcs", "0002")),
		},
		VertexKeyConfig: &schemas.VertexKeyConfig{
			AuthCredentials: staleMask("vert", "0003"),
		},
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey:    staleMask("beda", "0004"),
			SessionToken: secretPtr(staleMaskValue("beds", "0005")),
		},
		BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{
			SecretKey: staleMask("mant", "0006"),
		},
		SageMakerKeyConfig: &schemas.SageMakerKeyConfig{
			AccessKey: staleMask("sage", "0010"),
			SecretKey: staleMask("sags", "0011"),
			RoleARN:   secretPtr(staleMaskValue("arn:", "rent")),
		},
		VLLMKeyConfig:       &schemas.VLLMKeyConfig{URL: staleMask("vllm", "0007")},
		OllamaKeyConfig:     &schemas.OllamaKeyConfig{URL: staleMask("olla", "0008")},
		SGLKeyConfig:        &schemas.SGLKeyConfig{URL: staleMask("sgla", "0009")},
		CloudflareKeyConfig: &schemas.CloudflareKeyConfig{AccountID: staleMask("0123", "cdef")},
	}

	merged := merge(oldRaw, update)
	checks := []struct {
		name string
		got  string
		want string
	}{
		{"azure endpoint", merged.AzureKeyConfig.Endpoint.GetValue(), oldRaw.AzureKeyConfig.Endpoint.GetValue()},
		{"azure client secret", merged.AzureKeyConfig.ClientSecret.GetValue(), oldRaw.AzureKeyConfig.ClientSecret.GetValue()},
		{"vertex credentials", merged.VertexKeyConfig.AuthCredentials.GetValue(), oldRaw.VertexKeyConfig.AuthCredentials.GetValue()},
		{"bedrock access key", merged.BedrockKeyConfig.AccessKey.GetValue(), oldRaw.BedrockKeyConfig.AccessKey.GetValue()},
		{"bedrock session token", merged.BedrockKeyConfig.SessionToken.GetValue(), oldRaw.BedrockKeyConfig.SessionToken.GetValue()},
		{"mantle secret key", merged.BedrockMantleKeyConfig.SecretKey.GetValue(), oldRaw.BedrockMantleKeyConfig.SecretKey.GetValue()},
		{"sagemaker access key", merged.SageMakerKeyConfig.AccessKey.GetValue(), oldRaw.SageMakerKeyConfig.AccessKey.GetValue()},
		{"sagemaker secret key", merged.SageMakerKeyConfig.SecretKey.GetValue(), oldRaw.SageMakerKeyConfig.SecretKey.GetValue()},
		{"sagemaker role arn", merged.SageMakerKeyConfig.RoleARN.GetValue(), oldRaw.SageMakerKeyConfig.RoleARN.GetValue()},
		{"vllm url", merged.VLLMKeyConfig.URL.GetValue(), oldRaw.VLLMKeyConfig.URL.GetValue()},
		{"ollama url", merged.OllamaKeyConfig.URL.GetValue(), oldRaw.OllamaKeyConfig.URL.GetValue()},
		{"sgl url", merged.SGLKeyConfig.URL.GetValue(), oldRaw.SGLKeyConfig.URL.GetValue()},
		{"cloudflare account id", merged.CloudflareKeyConfig.AccountID.GetValue(), oldRaw.CloudflareKeyConfig.AccountID.GetValue()},
	}
	for _, check := range checks {
		if check.got != check.want {
			t.Errorf("%s: expected stored value %q, got %q", check.name, check.want, check.got)
		}
	}

	update.VLLMKeyConfig.URL = secret("env.NEW_VLLM_URL")
	merged = merge(oldRaw, update)
	if !merged.VLLMKeyConfig.URL.IsFromEnv() || merged.VLLMKeyConfig.URL.GetRawRef() != "env.NEW_VLLM_URL" {
		t.Fatalf("expected nested env ref applied, got ref=%q", merged.VLLMKeyConfig.URL.GetRawRef())
	}
}

func TestMergeUpdatedKey_RejectsMaskWithoutStoredCounterpart(t *testing.T) {
	h := &ProviderHandler{}
	mask := *schemas.NewSecretVar("abcd" + strings.Repeat("*", 24) + "wxyz")

	tests := []struct {
		name    string
		oldRaw  schemas.Key
		update  schemas.Key
		wantErr string
	}{
		{
			name:    "missing config section",
			oldRaw:  schemas.Key{},
			update:  schemas.Key{VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: mask}},
			wantErr: "vllm_key_config.url",
		},
		{
			name: "missing optional field",
			oldRaw: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				AccessKey: *schemas.NewSecretVar("stored-access-key"),
			}},
			update: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				SessionToken: schemas.NewSecretVar(mask.GetValue()),
			}},
			wantErr: "bedrock_key_config.session_token",
		},
		{
			name: "empty stored value",
			oldRaw: schemas.Key{VLLMKeyConfig: &schemas.VLLMKeyConfig{
				URL: *schemas.NewSecretVar(""),
			}},
			update:  schemas.Key{VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: mask}},
			wantErr: "vllm_key_config.url",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := h.mergeUpdatedKey(tt.oldRaw, tt.update)
			if err == nil {
				t.Fatal("expected masked preview without stored counterpart to fail")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error to name %q, got %q", tt.wantErr, err)
			}
		})
	}
}

// validateProviderKeyURL must enforce every nested field config.schema.json
// marks as required, so neither create nor a masked-update merge can persist a
// key missing them.
func TestValidateProviderKeyRequiredNestedFields(t *testing.T) {
	region := schemas.NewSecretVar("us-east-1")
	cases := []struct {
		name     string
		provider schemas.ModelProvider
		key      schemas.Key
		wantErr  string
	}{
		{"azure missing endpoint", schemas.Azure, schemas.Key{AzureKeyConfig: &schemas.AzureKeyConfig{}}, "azure_key_config.endpoint"},
		{"azure nil config", schemas.Azure, schemas.Key{}, "azure_key_config.endpoint"},
		{"azure ok", schemas.Azure, schemas.Key{AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar("https://x.openai.azure.com")}}, ""},
		{"bedrock missing region", schemas.Bedrock, schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{}}, "bedrock_key_config.region"},
		{"bedrock ok", schemas.Bedrock, schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{Region: region}}, ""},
		{"mantle missing region", schemas.BedrockMantle, schemas.Key{BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{}}, "bedrock_mantle_key_config.region"},
		{"mantle ok", schemas.BedrockMantle, schemas.Key{BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{Region: region}}, ""},
		{"sagemaker missing region", schemas.SageMaker, schemas.Key{SageMakerKeyConfig: &schemas.SageMakerKeyConfig{}}, "sagemaker_key_config.region"},
		{"sagemaker nil config", schemas.SageMaker, schemas.Key{}, "sagemaker_key_config.region"},
		{"sagemaker ok", schemas.SageMaker, schemas.Key{SageMakerKeyConfig: &schemas.SageMakerKeyConfig{Region: region}}, ""},
		{"vllm missing url", schemas.VLLM, schemas.Key{VLLMKeyConfig: &schemas.VLLMKeyConfig{ModelName: "m"}}, "vllm_key_config.url"},
		{"vllm missing model_name", schemas.VLLM, schemas.Key{VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: *schemas.NewSecretVar("http://vllm:8000")}}, "vllm_key_config.model_name"},
		{"vllm ok", schemas.VLLM, schemas.Key{VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: *schemas.NewSecretVar("http://vllm:8000"), ModelName: "m"}}, ""},
		{"openai unaffected", schemas.OpenAI, schemas.Key{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateProviderKeyURL(tc.provider, tc.key)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// TestMergeUpdatedKey_OAuthKeyConfig covers the masked-update path for oauth_key_config: a
// client that edits one field sends back a mask for every secret it did not touch, and the
// merge must restore the stored secret rather than persist the asterisks.
func TestMergeUpdatedKey_OAuthKeyConfig(t *testing.T) {
	h := &ProviderHandler{}
	secret := func(v string) *schemas.SecretVar { return schemas.NewSecretVar(v) }
	mask := func(prefix, suffix string) *schemas.SecretVar {
		return secret(prefix + strings.Repeat("*", 24) + suffix)
	}
	stored := func() schemas.Key {
		return schemas.Key{OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType:    schemas.OAuthGrantJWTBearer,
			TokenURL:     *secret("https://idp.example/oauth2/token"),
			ClientID:     secret("client-123"),
			ClientSecret: secret("client-secret-456"),
			PrivateKey:   secret(pkcs1TestPEM(t)),
			Issuer:       "client-123",
			Audience:     "api://acme",
		}}
	}

	t.Run("masks resolve back to the stored values", func(t *testing.T) {
		update := schemas.Key{OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType:    schemas.OAuthGrantJWTBearer,
			TokenURL:     *mask("http", "oken"),
			ClientID:     mask("clie", "-123"),
			ClientSecret: mask("clie", "-456"),
			PrivateKey:   mask("----", "----"),
			Issuer:       "client-123",
			Audience:     "api://other",
		}}
		merged, err := h.mergeUpdatedKey(stored(), update)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		cfg := merged.OAuthKeyConfig
		if cfg == nil {
			t.Fatal("the oauth config was dropped by the merge")
		}
		for _, c := range []struct{ name, got, want string }{
			{"token_url", cfg.TokenURL.GetValue(), "https://idp.example/oauth2/token"},
			{"client_id", cfg.ClientID.GetValue(), "client-123"},
			{"client_secret", cfg.ClientSecret.GetValue(), "client-secret-456"},
			{"private_key", cfg.PrivateKey.GetValue(), pkcs1TestPEM(t)},
		} {
			if c.got != c.want {
				t.Errorf("%s: got %q, want the stored value %q", c.name, c.got, c.want)
			}
		}
		if cfg.Audience != "api://other" {
			t.Errorf("audience: got %q, want the updated literal", cfg.Audience)
		}
	})

	t.Run("a mask with no stored counterpart is rejected", func(t *testing.T) {
		update := schemas.Key{OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *secret("https://idp.example/token"),
			ClientID: secret("id"), ClientSecret: mask("abcd", "wxyz"),
		}}
		if _, err := h.mergeUpdatedKey(schemas.Key{}, update); err == nil {
			t.Fatal("expected an error when a mask has no stored value behind it")
		}
	})

	t.Run("unmasked literals overwrite the stored values", func(t *testing.T) {
		update := schemas.Key{OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *secret("https://idp2.example/token"),
			ClientID: secret("new-id"), ClientSecret: secret("new-secret"),
		}}
		merged, err := h.mergeUpdatedKey(stored(), update)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		cfg := merged.OAuthKeyConfig
		if cfg.ClientSecret.GetValue() != "new-secret" || cfg.TokenURL.GetValue() != "https://idp2.example/token" {
			t.Errorf("literals were not applied: %q %q", cfg.ClientSecret.GetValue(), cfg.TokenURL.GetValue())
		}
		if cfg.PrivateKey != nil {
			t.Errorf("a field the update left out must not be resurrected from the stored config")
		}
	})

	t.Run("masked extra_params values resolve back to the stored values", func(t *testing.T) {
		storedWithParams := stored()
		storedWithParams.OAuthKeyConfig.ExtraParams = map[string]string{"client_assertion": "assertion-secret", "resource": "api://acme"}
		update := schemas.Key{OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantJWTBearer, TokenURL: *secret("https://idp.example/oauth2/token"),
			PrivateKey: secret(pkcs1TestPEM(t)), Issuer: "client-123", Audience: "api://acme",
			ExtraParams: map[string]string{"client_assertion": "asse" + strings.Repeat("*", 24) + "cret", "resource": "api://other"},
		}}
		merged, err := h.mergeUpdatedKey(storedWithParams, update)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		if merged.OAuthKeyConfig.ExtraParams["client_assertion"] != "assertion-secret" {
			t.Errorf("client_assertion: got %q, want the stored value", merged.OAuthKeyConfig.ExtraParams["client_assertion"])
		}
		if merged.OAuthKeyConfig.ExtraParams["resource"] != "api://other" {
			t.Errorf("resource: got %q, want the new literal", merged.OAuthKeyConfig.ExtraParams["resource"])
		}
	})

	t.Run("a masked extra_params value that looks like a secret reference restores the stored string", func(t *testing.T) {
		// "env.production" is sent to the token endpoint verbatim; it is not a Bifrost reference.
		// The GET masks it, and the masked form must resolve back to the stored string.
		storedWithParams := stored()
		storedWithParams.OAuthKeyConfig.ExtraParams = map[string]string{"resource": "env.production"}
		masked := storedWithParams.OAuthKeyConfig.Redacted().ExtraParams["resource"]
		update := schemas.Key{OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantJWTBearer, TokenURL: *secret("https://idp.example/oauth2/token"),
			PrivateKey: secret(pkcs1TestPEM(t)), Issuer: "client-123", Audience: "api://acme",
			ExtraParams: map[string]string{"resource": masked},
		}}
		merged, err := h.mergeUpdatedKey(storedWithParams, update)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		if merged.OAuthKeyConfig.ExtraParams["resource"] != "env.production" {
			t.Errorf("resource: got %q, want the stored string restored from its mask %q", merged.OAuthKeyConfig.ExtraParams["resource"], masked)
		}
	})

	// The UI switches auth methods by sending an explicit empty value (API key -> OAuth) or an
	// explicit null section (OAuth -> API key). Both must clear the stored half; an omitted
	// field keeps it. resolveKey prefers a static value, so a surviving one silently wins.
	t.Run("an explicit empty value clears the stored static key", func(t *testing.T) {
		old := stored()
		old.Value = *secret("sk-old")
		decoded, err := decodeKeyUpdate([]byte(`{"name":"k","value":""}`), old)
		if err != nil {
			t.Fatalf("decodeKeyUpdate: %v", err)
		}
		merged, err := h.mergeUpdatedKey(old, decoded)
		if err != nil {
			t.Fatalf("mergeUpdatedKey: %v", err)
		}
		if merged.Value.GetValue() != "" {
			t.Fatalf("value = %q, want cleared", merged.Value.GetValue())
		}
	})

	t.Run("an explicit null clears the stored oauth block", func(t *testing.T) {
		decoded, err := decodeKeyUpdate([]byte(`{"name":"k","value":"sk-new","oauth_key_config":null}`), stored())
		if err != nil {
			t.Fatalf("decodeKeyUpdate: %v", err)
		}
		if decoded.OAuthKeyConfig != nil {
			t.Fatal("an explicit null must clear the stored oauth_key_config")
		}
	})

	t.Run("an update without the section keeps the stored one", func(t *testing.T) {
		body := []byte(`{"name":"renamed"}`)
		decoded, err := decodeKeyUpdate(body, stored())
		if err != nil {
			t.Fatalf("decodeKeyUpdate: %v", err)
		}
		if decoded.OAuthKeyConfig == nil || decoded.OAuthKeyConfig.ClientSecret.GetValue() != "client-secret-456" {
			t.Fatal("an omitted oauth_key_config must keep the stored section")
		}
	})
}

// TestValidateProviderKeyOAuthKeyConfig pins the setup-time checks on oauth_key_config: it is
// accepted on any provider's key, must be whole for its grant, and literal values are
// shape-checked so a typo fails at save rather than at the first inference call.
func TestValidateProviderKeyOAuthKeyConfig(t *testing.T) {
	cc := func(mutate func(*schemas.OAuthKeyConfig)) *schemas.OAuthKeyConfig {
		c := &schemas.OAuthKeyConfig{
			GrantType:    schemas.OAuthGrantClientCredentials,
			TokenURL:     *schemas.NewSecretVar("https://idp.example/oauth2/token"),
			ClientID:     schemas.NewSecretVar("id"),
			ClientSecret: schemas.NewSecretVar("secret"),
		}
		if mutate != nil {
			mutate(c)
		}
		return c
	}
	jb := func(mutate func(*schemas.OAuthKeyConfig)) *schemas.OAuthKeyConfig {
		c := &schemas.OAuthKeyConfig{
			GrantType:  schemas.OAuthGrantJWTBearer,
			TokenURL:   *schemas.NewSecretVar("https://idp.example/oauth2/token"),
			PrivateKey: schemas.NewSecretVar(pkcs1TestPEM(t)),
			Issuer:     "client",
			Audience:   "https://idp.example/oauth2/token",
		}
		if mutate != nil {
			mutate(c)
		}
		return c
	}
	tests := []struct {
		name     string
		provider schemas.ModelProvider
		key      schemas.Key
		wantErr  string
	}{
		{"client_credentials on openai", schemas.OpenAI, schemas.Key{OAuthKeyConfig: cc(nil)}, ""},
		{"jwt_bearer on openai", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(nil)}, ""},
		{"jwt_bearer with a PKCS#8 key", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.PrivateKey = schemas.NewSecretVar(pkcs8TestPEM(t)) })}, ""},
		{"http on loopback is allowed", schemas.OpenAI, schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.TokenURL = *schemas.NewSecretVar("http://127.0.0.1:9/token") })}, ""},
		{"http on localhost in any letter case is allowed, as in core", schemas.OpenAI, schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.TokenURL = *schemas.NewSecretVar("http://LOCALHOST:8080/token") })}, ""},
		{"env-backed token url is not shape checked", schemas.OpenAI, schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.TokenURL = *schemas.NewSecretVar("env.IDP_TOKEN_URL") })}, ""},
		{"userinfo in the token url is refused", schemas.OpenAI, schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) {
			c.TokenURL = *schemas.NewSecretVar("https://user:pass@idp.example/token")
		})}, "must not carry userinfo, a query, or a fragment"},
		{"a query in the token url is refused", schemas.OpenAI, schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) {
			c.TokenURL = *schemas.NewSecretVar("https://idp.example/token?client_secret=x")
		})}, "must not carry userinfo, a query, or a fragment"},
		{"a fragment in the token url is refused", schemas.OpenAI, schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) {
			c.TokenURL = *schemas.NewSecretVar("https://idp.example/token#frag")
		})}, "must not carry userinfo, a query, or a fragment"},
		{"plain http is refused", schemas.OpenAI, schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.TokenURL = *schemas.NewSecretVar("http://idp.example/token") })}, "https"},
		{"missing client secret", schemas.OpenAI, schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.ClientSecret = nil })}, "client_secret"},
		{"jwt_bearer missing audience", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.Audience = "" })}, "audience is required"},
		{"jwt_bearer literal key is not a PEM", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.PrivateKey = schemas.NewSecretVar("not a key") })}, "RSA or EC private key"},
		{"jwt_bearer env-backed key is not shape checked", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.PrivateKey = schemas.NewSecretVar("env.IDP_KEY") })}, ""},
		{"an EC key under the default RS256 is refused at save", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) {
			c.PrivateKey = schemas.NewSecretVar(ecCurveTestPEM(t, elliptic.P256(), false))
			c.SigningAlgorithm = ""
		})}, "signing_algorithm"},
		{"an RSA key with ES256 is refused at save", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) {
			c.PrivateKey = schemas.NewSecretVar(pkcs1TestPEM(t))
			c.SigningAlgorithm = "ES256"
		})}, "signing_algorithm"},
		{"a P-384 key with ES256 is refused at save", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) {
			c.PrivateKey = schemas.NewSecretVar(ecCurveTestPEM(t, elliptic.P384(), false))
			c.SigningAlgorithm = "ES256"
		})}, "signing_algorithm"},
		{"a P-256 key with ES256 is accepted", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) {
			c.PrivateKey = schemas.NewSecretVar(ecCurveTestPEM(t, elliptic.P256(), false))
			c.SigningAlgorithm = "ES256"
		})}, ""},
		{"a P-384 PKCS#8 key with ES384 is accepted", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) {
			c.PrivateKey = schemas.NewSecretVar(ecCurveTestPEM(t, elliptic.P384(), true))
			c.SigningAlgorithm = "ES384"
		})}, ""},
		{"a P-521 key with ES512 is accepted", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) {
			c.PrivateKey = schemas.NewSecretVar(ecCurveTestPEM(t, elliptic.P521(), false))
			c.SigningAlgorithm = "ES512"
		})}, ""},
		{"an RSA key with PS256 is accepted", schemas.OpenAI, schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) {
			c.PrivateKey = schemas.NewSecretVar(pkcs8TestPEM(t))
			c.SigningAlgorithm = "PS256"
		})}, ""},
		{"a half block behind a value is still refused", schemas.OpenAI, schemas.Key{Value: *schemas.NewSecretVar("sk"), OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.GrantType = "" })}, "grant_type is required"},
		{"refused on a provider that does not resolve it", schemas.Anthropic, schemas.Key{Value: *schemas.NewSecretVar("sk"), OAuthKeyConfig: cc(nil)}, "only supported on openai"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateProviderKeyURL(tt.provider, tt.key)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}

	t.Run("the token url is a dial target", func(t *testing.T) {
		targets := keyDialTargets(schemas.Key{OAuthKeyConfig: cc(nil)})
		if targets["oauth_key_config.token_url"] == nil {
			t.Fatal("oauth_key_config.token_url must be guarded as a caller-chosen dial target")
		}
	})
}

// anthropicWIFTestConfig is a complete workload identity block reading its token from a file.
func anthropicWIFTestConfig(mutate func(*schemas.AnthropicWorkloadIdentityConfig)) *schemas.AnthropicKeyConfig {
	wif := &schemas.AnthropicWorkloadIdentityConfig{
		FederationRuleID: *schemas.NewSecretVar("fdrl_01abc"),
		OrganizationID:   *schemas.NewSecretVar("8c1d0f5e-0000-4000-8000-000000000001"),
		ServiceAccountID: *schemas.NewSecretVar("svac_01def"),
		IdentitySource:   &schemas.IdentitySource{Type: schemas.IdentitySourceFile, Path: schemas.NewSecretVar("/var/run/secrets/anthropic/token")},
	}
	if mutate != nil {
		mutate(wif)
	}
	return &schemas.AnthropicKeyConfig{WorkloadIdentity: wif}
}

func inlineIdentitySource(token *schemas.SecretVar) *schemas.IdentitySource {
	return &schemas.IdentitySource{Type: schemas.IdentitySourceInline, Token: token}
}

// TestValidateProviderKeyAnthropicWorkloadIdentity pins the setup-time checks on
// anthropic_key_config.workload_identity, which mirror core's validateKey: anthropic-based
// providers only, and a whole block whenever the key has no static value.
func TestValidateProviderKeyAnthropicWorkloadIdentity(t *testing.T) {
	withToken := func(c *schemas.AnthropicWorkloadIdentityConfig) {
		c.IdentitySource = inlineIdentitySource(schemas.NewSecretVar("eyJhbGciOiJSUzI1NiJ9.e30.c2ln"))
	}
	tests := []struct {
		name     string
		provider schemas.ModelProvider
		key      schemas.Key
		wantErr  string
	}{
		{"token file on anthropic", schemas.Anthropic, schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(nil)}, ""},
		{"literal token on anthropic", schemas.Anthropic, schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(withToken)}, ""},
		{"env-backed identifiers are accepted unresolved", schemas.Anthropic, schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.OrganizationID = *schemas.NewSecretVar("env.WIF_TEST_UNSET_ORG_ID")
		})}, ""},
		{"missing organization", schemas.Anthropic, schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.OrganizationID = schemas.SecretVar{}
		})}, "organization_id is required"},
		{"a file source that also carries a token", schemas.Anthropic, schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource.Token = schemas.NewSecretVar("eyJhbGciOiJSUzI1NiJ9.e30.c2ln")
		})}, "of type file needs path and no token"},
		{"no identity source", schemas.Anthropic, schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource = nil
		})}, "identity_source is required"},
		{"an unknown source type", schemas.Anthropic, schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource.Type = "gcp_metadata"
		})}, "identity_source.type must be file or inline"},
		{"a half block behind a static value is accepted, as in core", schemas.Anthropic, schemas.Key{Value: *schemas.NewSecretVar("sk-ant"), AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.ServiceAccountID = schemas.SecretVar{}
		})}, ""},
		{"refused on openai", schemas.OpenAI, schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(nil)}, "only supported on anthropic"},
		{"refused on openai behind a value", schemas.OpenAI, schemas.Key{Value: *schemas.NewSecretVar("sk"), AnthropicKeyConfig: anthropicWIFTestConfig(nil)}, "only supported on anthropic"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateProviderKeyURL(tt.provider, tt.key)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}

	t.Run("the identity source path is guarded like a dial target", func(t *testing.T) {
		targets := keyDialTargets(schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(nil)})
		if targets["anthropic_key_config.workload_identity.identity_source.path"] == nil {
			t.Fatal("identity_source.path picks the local file posted upstream and must need a genuine admin session")
		}
		inline := keyDialTargets(schemas.Key{AnthropicKeyConfig: anthropicWIFTestConfig(withToken)})
		if len(inline) != 0 {
			t.Fatalf("an inline identity token reads no local file and dials nothing new, got %v", inline)
		}
	})
}

// TestMergeUpdatedKey_AnthropicWorkloadIdentity covers the masked-update path: the UI sends back
// the mask it was shown for the identity token, and for identifiers that came back masked because
// they were secret-backed, and the merge must restore the stored values.
func TestMergeUpdatedKey_AnthropicWorkloadIdentity(t *testing.T) {
	h := &ProviderHandler{}
	const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ3b3JrbG9hZCJ9.c2lnbmF0dXJl"
	stored := func() schemas.Key {
		return schemas.Key{Name: "k", AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource = inlineIdentitySource(schemas.NewSecretVar(jwt))
			c.WorkspaceID = schemas.NewSecretVar("wrkspc_01ghi")
		})}
	}
	masked := func(v string) *schemas.SecretVar {
		return schemas.NewSecretVar(v[:4] + strings.Repeat("*", 24) + v[len(v)-4:])
	}

	t.Run("masks resolve back to the stored values", func(t *testing.T) {
		update := schemas.Key{Name: "k", AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource = inlineIdentitySource(masked(jwt))
			c.WorkspaceID = masked("wrkspc_01ghi")
			c.ServiceAccountID = *schemas.NewSecretVar("svac_02new")
		})}
		merged, err := h.mergeUpdatedKey(stored(), update)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		wif := merged.AnthropicKeyConfig.WorkloadIdentity
		if got := wif.IdentitySource.Token.GetValue(); got != jwt {
			t.Errorf("identity_source.token: got %q, want the stored token", got)
		}
		if got := wif.WorkspaceID.GetValue(); got != "wrkspc_01ghi" {
			t.Errorf("workspace_id: got %q, want the stored value", got)
		}
		if got := wif.ServiceAccountID.GetValue(); got != "svac_02new" {
			t.Errorf("service_account_id: got %q, want the new literal", got)
		}
	})

	t.Run("the redacted GET body round-trips to the stored token", func(t *testing.T) {
		update := schemas.Key{Name: "k", AnthropicKeyConfig: stored().AnthropicKeyConfig.Redacted()}
		merged, err := h.mergeUpdatedKey(stored(), update)
		if err != nil {
			t.Fatalf("mergeUpdatedKey returned error: %v", err)
		}
		if got := merged.AnthropicKeyConfig.WorkloadIdentity.IdentitySource.Token.GetValue(); got != jwt {
			t.Errorf("identity_source.token: got %q, want the stored token", got)
		}
	})

	t.Run("a mask with no stored counterpart is rejected", func(t *testing.T) {
		update := schemas.Key{Name: "k", AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource = inlineIdentitySource(masked(jwt))
		})}
		_, err := h.mergeUpdatedKey(schemas.Key{Name: "k"}, update)
		if err == nil || !strings.Contains(err.Error(), "anthropic_key_config.workload_identity.identity_source.token") {
			t.Fatalf("expected the mask to be refused naming the field, got %v", err)
		}
	})

	t.Run("an update without the section keeps the stored one", func(t *testing.T) {
		decoded, err := decodeKeyUpdate([]byte(`{"name":"renamed"}`), stored())
		if err != nil {
			t.Fatalf("decodeKeyUpdate: %v", err)
		}
		if !decoded.AnthropicKeyConfig.HasWorkloadIdentity() || decoded.AnthropicKeyConfig.WorkloadIdentity.IdentitySource.Token.GetValue() != jwt {
			t.Fatal("an omitted anthropic_key_config must keep the stored section")
		}
	})

	t.Run("an explicit null clears the stored section", func(t *testing.T) {
		decoded, err := decodeKeyUpdate([]byte(`{"name":"k","value":"sk-ant","anthropic_key_config":null}`), stored())
		if err != nil {
			t.Fatalf("decodeKeyUpdate: %v", err)
		}
		if decoded.AnthropicKeyConfig != nil {
			t.Fatal("an explicit null must clear the stored anthropic_key_config")
		}
	})
}

// TestProviderKeyWrites_AnthropicWorkloadIdentity drives both write handlers: a valueless key is
// accepted when it federates on an anthropic-based provider and refused everywhere else, an
// incomplete block is a 400, and an update echoing the masked token keeps the stored token.
func TestProviderKeyWrites_AnthropicWorkloadIdentity(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ3b3JrbG9hZCJ9.c2lnbmF0dXJl"
	const block = `{"workload_identity":{"federation_rule_id":"fdrl_01abc","organization_id":"8c1d0f5e-0000-4000-8000-000000000001","service_account_id":"svac_01def","identity_source":{"type":"inline","token":"` + jwt + `"}}}`

	createCases := []struct {
		name       string
		provider   schemas.ModelProvider
		config     configstore.ProviderConfig
		body       string
		wantStatus int
		wantBody   string
	}{
		{"valueless federated key on anthropic", schemas.Anthropic, configstore.ProviderConfig{},
			`{"name":"wif","weight":1,"anthropic_key_config":` + block + `}`, fasthttp.StatusOK, ""},
		{"federated key with the UI's empty value object", schemas.Anthropic, configstore.ProviderConfig{},
			`{"name":"wif","value":{"value":""},"weight":1,"anthropic_key_config":` + block + `}`, fasthttp.StatusOK, ""},
		{"valueless federated key on a custom anthropic provider", "acme-anthropic",
			configstore.ProviderConfig{CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.Anthropic}},
			`{"name":"wif","weight":1,"anthropic_key_config":` + block + `}`, fasthttp.StatusOK, ""},
		{"federated key on openai", schemas.OpenAI, configstore.ProviderConfig{},
			`{"name":"wif","weight":1,"anthropic_key_config":` + block + `}`, fasthttp.StatusBadRequest, "only supported on anthropic"},
		{"a source carrying both a path and a token", schemas.Anthropic, configstore.ProviderConfig{},
			`{"name":"wif","weight":1,"anthropic_key_config":{"workload_identity":{"federation_rule_id":"fdrl_01abc","organization_id":"org","service_account_id":"svac_01def","identity_source":{"type":"file","path":"/f","token":"t"}}}}`,
			fasthttp.StatusBadRequest, "of type file needs path and no token"},
		{"the flat identity_token_file field is no longer accepted", schemas.Anthropic, configstore.ProviderConfig{},
			`{"name":"wif","weight":1,"anthropic_key_config":{"workload_identity":{"federation_rule_id":"fdrl_01abc","organization_id":"org","service_account_id":"svac_01def","identity_token_file":"/f"}}}`,
			fasthttp.StatusBadRequest, `unknown field \"identity_token_file\"`},
		{"missing federation rule", schemas.Anthropic, configstore.ProviderConfig{},
			`{"name":"wif","weight":1,"anthropic_key_config":{"workload_identity":{"organization_id":"org","service_account_id":"svac_01def","identity_source":{"type":"file","path":"/f"}}}}`,
			fasthttp.StatusBadRequest, "federation_rule_id is required"},
		{"an empty key is still refused", schemas.Anthropic, configstore.ProviderConfig{},
			`{"name":"wif","weight":1,"anthropic_key_config":{}}`, fasthttp.StatusBadRequest, "Key value must not be empty"},
	}
	for _, tc := range createCases {
		t.Run("create "+tc.name, func(t *testing.T) {
			h := withLiveProviders(&ProviderHandler{
				config:  libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{tc.provider: tc.config}, nil),
				manager: &mockProviderManager{},
			})
			attachBifrostClient(t, h.config)
			ctx := newTestRequestCtx(tc.body)
			ctx.SetUserValue("provider", string(tc.provider))
			h.createProviderKey(ctx)
			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status got %d, want %d; body=%s", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
			}
			body := string(ctx.Response.Body())
			keys := h.config.GetProviderKeys(tc.provider)
			if tc.wantStatus != fasthttp.StatusOK {
				if !strings.Contains(body, tc.wantBody) {
					t.Fatalf("expected the error to contain %q, got %s", tc.wantBody, body)
				}
				if len(keys) != 0 {
					t.Fatalf("a rejected key must not be stored, got %d keys", len(keys))
				}
				return
			}
			if strings.Contains(body, jwt) {
				t.Fatalf("the response must not echo the identity token: %s", body)
			}
			if len(keys) != 1 || !keys[0].AnthropicKeyConfig.HasWorkloadIdentity() || keys[0].AnthropicKeyConfig.WorkloadIdentity.IdentitySource.Token.GetValue() != jwt {
				t.Fatalf("expected the federated key stored with its token, got %+v", keys)
			}
		})
	}

	t.Run("update echoing the masked token keeps the stored token", func(t *testing.T) {
		stored := schemas.Key{ID: "key-1", Name: "wif", Weight: 1, AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource = inlineIdentitySource(schemas.NewSecretVar(jwt))
		})}
		h := withLiveProviders(&ProviderHandler{
			config:  libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Anthropic: {}}, map[schemas.ModelProvider][]schemas.Key{schemas.Anthropic: {stored}}),
			manager: &mockProviderManager{},
		})
		attachBifrostClient(t, h.config)
		masked := jwt[:4] + strings.Repeat("*", 24) + jwt[len(jwt)-4:]
		ctx := newTestRequestCtx(`{"name":"wif","weight":2,"anthropic_key_config":{"workload_identity":{"federation_rule_id":"fdrl_01abc","organization_id":"8c1d0f5e-0000-4000-8000-000000000001","service_account_id":"svac_01def","identity_source":{"type":"inline","token":"` + masked + `"}}}}`)
		ctx.SetUserValue("provider", string(schemas.Anthropic))
		ctx.SetUserValue("key_id", "key-1")
		h.updateProviderKey(ctx)
		if ctx.Response.StatusCode() != fasthttp.StatusOK {
			t.Fatalf("status got %d, want 200; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
		}
		got := h.config.GetProviderKeys(schemas.Anthropic)[0]
		if got.Weight != 2 {
			t.Fatalf("weight got %v, want the update applied", got.Weight)
		}
		if !got.AnthropicKeyConfig.HasWorkloadIdentity() || got.AnthropicKeyConfig.WorkloadIdentity.IdentitySource.Token.GetValue() != jwt {
			t.Fatalf("the stored identity token must survive a masked update, got %+v", got.AnthropicKeyConfig)
		}
	})

	// The UI edits a key by sending back the GET body it was shown: value as {"value":""}, the
	// masked token, and env-backed identifiers in their redacted object form.
	t.Run("update sending the redacted GET body back keeps every stored secret", func(t *testing.T) {
		t.Setenv("WIF_HANDLER_TEST_SVAC", "svac_from_environment_0123")
		stored := schemas.Key{ID: "key-1", Name: "wif", Weight: 1, AnthropicKeyConfig: anthropicWIFTestConfig(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.ServiceAccountID = *schemas.NewSecretVar("env.WIF_HANDLER_TEST_SVAC")
			c.IdentitySource = inlineIdentitySource(schemas.NewSecretVar(jwt))
		})}
		h := withLiveProviders(&ProviderHandler{
			config:  libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Anthropic: {}}, map[schemas.ModelProvider][]schemas.Key{schemas.Anthropic: {stored}}),
			manager: &mockProviderManager{},
		})
		attachBifrostClient(t, h.config)
		redacted, err := h.redactedKeyOf(context.Background(), schemas.Anthropic, "key-1")
		if err != nil {
			t.Fatalf("key-1 must be configured: %v", err)
		}
		redacted.Weight = 3
		body, err := sonic.Marshal(redacted)
		if err != nil {
			t.Fatalf("marshal redacted key: %v", err)
		}
		if strings.Contains(string(body), jwt) || strings.Contains(string(body), "from_environment") {
			t.Fatalf("precondition: the GET body must not carry the secrets: %s", body)
		}
		if !strings.Contains(string(body), `"value":{"value":""`) {
			t.Fatalf("precondition: a federated key's value is sent as an empty SecretVar object: %s", body)
		}
		ctx := newTestRequestCtx(string(body))
		ctx.SetUserValue("provider", string(schemas.Anthropic))
		ctx.SetUserValue("key_id", "key-1")
		h.updateProviderKey(ctx)
		if ctx.Response.StatusCode() != fasthttp.StatusOK {
			t.Fatalf("status got %d, want 200; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
		}
		got := h.config.GetProviderKeys(schemas.Anthropic)[0]
		if got.Weight != 3 {
			t.Fatalf("weight got %v, want the update applied", got.Weight)
		}
		wif := got.AnthropicKeyConfig.WorkloadIdentity
		if wif.IdentitySource.Token.GetValue() != jwt {
			t.Errorf("identity_source.token: got %q, want the stored token", wif.IdentitySource.Token.GetValue())
		}
		if !wif.ServiceAccountID.IsFromEnv() || wif.ServiceAccountID.GetRawRef() != "env.WIF_HANDLER_TEST_SVAC" {
			t.Errorf("service_account_id: got %+v, want the stored env reference", wif.ServiceAccountID)
		}
		if wif.FederationRuleID.GetValue() != "fdrl_01abc" || wif.OrganizationID.GetValue() != "8c1d0f5e-0000-4000-8000-000000000001" {
			t.Errorf("plain identifiers changed: %q %q", wif.FederationRuleID.GetValue(), wif.OrganizationID.GetValue())
		}
	})

	t.Run("update patch semantics for the section", func(t *testing.T) {
		newHandler := func(t *testing.T) *ProviderHandler {
			stored := schemas.Key{ID: "key-1", Name: "wif", Weight: 1, AnthropicKeyConfig: anthropicWIFTestConfig(nil)}
			h := withLiveProviders(&ProviderHandler{
				config:  libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Anthropic: {}}, map[schemas.ModelProvider][]schemas.Key{schemas.Anthropic: {stored}}),
				manager: &mockProviderManager{},
			})
			attachBifrostClient(t, h.config)
			return h
		}
		update := func(t *testing.T, h *ProviderHandler, body string) schemas.Key {
			ctx := newTestRequestCtx(body)
			ctx.SetUserValue("provider", string(schemas.Anthropic))
			ctx.SetUserValue("key_id", "key-1")
			h.updateProviderKey(ctx)
			if ctx.Response.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("status got %d, want 200; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
			}
			return h.config.GetProviderKeys(schemas.Anthropic)[0]
		}

		if got := update(t, newHandler(t), `{"weight":2}`); !got.AnthropicKeyConfig.HasWorkloadIdentity() {
			t.Fatal("an update omitting anthropic_key_config must keep the stored section")
		}
		got := update(t, newHandler(t), `{"value":"sk-ant-api","anthropic_key_config":null}`)
		if got.AnthropicKeyConfig != nil {
			t.Fatalf("an explicit null must clear the stored section, got %+v", got.AnthropicKeyConfig)
		}
		if got.Value.GetValue() != "sk-ant-api" {
			t.Fatalf("value got %q, want the new API key", got.Value.GetValue())
		}
	})
}

// refreshHandlerForTest builds a ProviderHandler with one keyed provider and a
// recording models manager.
func refreshHandlerForTest(t testing.TB, mgr *mockProviderManager) *ProviderHandler {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	return withLiveProviders(&ProviderHandler{
		config: libtest.FileOnly(t, &lib.Config{}, map[schemas.ModelProvider]configstore.ProviderConfig{
			"openai": {},
		}, map[schemas.ModelProvider][]schemas.Key{
			"openai": {{ID: "key-1"}},
		}),
		manager: mgr,
	})
}

func TestRefreshProviderModels_DelegatesToModelsManager(t *testing.T) {
	mgr := &mockProviderManager{}
	h := refreshHandlerForTest(t, mgr)

	ctx := newTestRequestCtx("")
	ctx.SetUserValue("provider", "openai")
	h.refreshProviderModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("status got %d, want 200; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(mgr.refreshProviderCalls) != 1 || mgr.refreshProviderCalls[0] != "openai" {
		t.Fatalf("expected one provider-level refresh for openai, got %v", mgr.refreshProviderCalls)
	}
}

func TestRefreshProviderKeyModels_DelegatesToModelsManager(t *testing.T) {
	mgr := &mockProviderManager{}
	h := refreshHandlerForTest(t, mgr)

	ctx := newTestRequestCtx("")
	ctx.SetUserValue("provider", "openai")
	ctx.SetUserValue("key_id", "key-1")
	h.refreshProviderKeyModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("status got %d, want 200; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(mgr.refreshKeyCalls) != 1 || mgr.refreshKeyCalls[0].keyID != "key-1" {
		t.Fatalf("expected one refresh for key-1, got %v", mgr.refreshKeyCalls)
	}
}

// A refresh already running for the provider must surface as 409 rather than
// stacking another (enabled keys x 2) burst of upstream calls, so the UI can
// tell the user to wait instead of silently doubling the load.
func TestRefreshProviderModels_InFlightReturns409(t *testing.T) {
	mgr := &mockProviderManager{refreshErr: ErrRefreshInProgress}
	h := refreshHandlerForTest(t, mgr)

	ctx := newTestRequestCtx("")
	ctx.SetUserValue("provider", "openai")
	h.refreshProviderModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusConflict {
		t.Fatalf("status got %d, want 409; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestRefreshProviderKeyModels_UnknownKeyReturns404(t *testing.T) {
	mgr := &mockProviderManager{}
	h := refreshHandlerForTest(t, mgr)

	ctx := newTestRequestCtx("")
	ctx.SetUserValue("provider", "openai")
	ctx.SetUserValue("key_id", "does-not-exist")
	h.refreshProviderKeyModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("status got %d, want 404; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(mgr.refreshKeyCalls) != 0 {
		t.Fatalf("expected no upstream refresh for an unknown key, got %v", mgr.refreshKeyCalls)
	}
}

func TestRefreshProviderModels_UnknownProviderReturns404(t *testing.T) {
	mgr := &mockProviderManager{}
	h := refreshHandlerForTest(t, mgr)

	ctx := newTestRequestCtx("")
	ctx.SetUserValue("provider", "does-not-exist")
	h.refreshProviderModels(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("status got %d, want 404; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(mgr.refreshProviderCalls) != 0 {
		t.Fatalf("expected no upstream refresh for an unknown provider, got %v", mgr.refreshProviderCalls)
	}
}

// TestDeleteProviderKey_KeylessProviderRemovesResidualKey is the recovery
// half of issue #8500. A provider switched from keyed to keyless keeps its old
// keys, and adding or updating keys there is rightly refused, but refusing the
// DELETE too left no API or UI path to ever remove them. Deleting can only
// shrink the key set of a provider that ignores keys, so it must go through.
func TestDeleteProviderKey_KeylessProviderRemovesResidualKey(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	const provider schemas.ModelProvider = "keyless-custom"
	h := withLiveProviders(&ProviderHandler{
		config: libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
			provider: {
				CustomProviderConfig: &schemas.CustomProviderConfig{
					IsKeyLess:        true,
					BaseProviderType: schemas.OpenAI,
				},
			},
		}, map[schemas.ModelProvider][]schemas.Key{
			provider: {{ID: "residual-key", Name: "residual", Value: *schemas.NewSecretVar("sk-residual"), Weight: 1, Enabled: schemas.Ptr(false)}},
		}),
		manager: &mockProviderManager{},
	})
	attachBifrostClient(t, h.config)

	ctx := newTestRequestCtx("")
	ctx.SetUserValue("provider", string(provider))
	ctx.SetUserValue("key_id", "residual-key")
	h.deleteProviderKey(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("delete residual key on keyless provider: status got %d, want 200; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if keys := h.config.GetProviderKeys(provider); len(keys) != 0 {
		t.Fatalf("residual key still stored after delete: %+v", keys)
	}
}

// Regression for the custom-provider path: required-field validation must run
// against the resolved BASE provider, not the custom route name, or a custom
// provider based on Bedrock would skip the region requirement entirely.
func TestCreateProviderKey_CustomBedrockRequiresRegion(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	h := withLiveProviders(&ProviderHandler{
		config: libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
			"aws-custom": {
				CustomProviderConfig: &schemas.CustomProviderConfig{
					BaseProviderType: schemas.Bedrock,
				},
			},
		}, nil),
		manager: &mockProviderManager{},
	})

	ctx := newTestRequestCtx(`{"value":"AKIAEXAMPLEKEY","weight":1.0,"bedrock_key_config":{}}`)
	ctx.SetUserValue("provider", "aws-custom")

	h.createProviderKey(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("custom-bedrock create without region: status got %d, want 400; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if body := string(ctx.Response.Body()); !strings.Contains(body, "bedrock_key_config.region") {
		t.Fatalf("expected bedrock_key_config.region error, got %s", body)
	}
}

// TestUpdateProviderKey_EndpointGuardWhenAuthBypassed pins that the fail-open bypass only
// blocks a key update that moves the dial destination. Keeping the stored endpoint and
// editing an unrelated field (weight) must still go through, or the auth-disabled UI
// cannot edit any existing Ollama/SGL/VLLM/Azure key.
func TestUpdateProviderKey_EndpointGuardWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	const storedURL = "http://localhost:11434"
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantURL    string
		wantWeight float64
	}{
		{
			name:       "unchanged endpoint, weight edit",
			body:       `{"weight":2,"ollama_key_config":{"url":"` + storedURL + `"}}`,
			wantStatus: fasthttp.StatusOK,
			wantURL:    storedURL,
			wantWeight: 2,
		},
		{
			name:       "changed endpoint",
			body:       `{"weight":1,"ollama_key_config":{"url":"http://169.254.169.254/"}}`,
			wantStatus: fasthttp.StatusForbidden,
			wantURL:    storedURL,
			wantWeight: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := withLiveProviders(&ProviderHandler{
				config: libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
					schemas.Ollama: {},
				}, map[schemas.ModelProvider][]schemas.Key{
					schemas.Ollama: {{
						ID:              "key-1",
						Name:            "ollama-key",
						Weight:          1,
						OllamaKeyConfig: &schemas.OllamaKeyConfig{URL: *schemas.NewSecretVar(storedURL)},
					}},
				}),
				manager: &mockProviderManager{},
			})
			attachBifrostClient(t, h.config)

			ctx := newTestRequestCtx(tc.body)
			ctx.SetUserValue("provider", string(schemas.Ollama))
			ctx.SetUserValue("key_id", "key-1")
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)

			h.updateProviderKey(ctx)

			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status got %d, want %d; body=%s", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
			}
			stored := h.config.GetProviderKeys(schemas.Ollama)[0]
			if got := stored.OllamaKeyConfig.URL.GetValue(); got != tc.wantURL {
				t.Fatalf("stored url got %q, want %q", got, tc.wantURL)
			}
			if stored.Weight != tc.wantWeight {
				t.Fatalf("stored weight got %v, want %v", stored.Weight, tc.wantWeight)
			}
		})
	}
}

// TestProviderKeyWeight_RejectsNegative pins that neither key write path stores a negative weight.
// Key selection draws a key by its share of the pool's total weight, and a negative weight once
// drove that total below zero, which panicked inside the request worker and took the gateway down.
func TestProviderKeyWeight_RejectsNegative(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	cases := []struct {
		name       string
		create     bool
		body       string
		wantStatus int
		wantWeight float64 // the stored weight of key-1 after the call
	}{
		{name: "create with a negative weight", create: true, body: `{"name":"new-key","value":"sk-test","weight":-1}`, wantStatus: fasthttp.StatusBadRequest, wantWeight: 1},
		{name: "create with a zero weight", create: true, body: `{"name":"new-key","value":"sk-test","weight":0}`, wantStatus: fasthttp.StatusOK, wantWeight: 1},
		{name: "update to a negative weight", body: `{"name":"openai-key","weight":-0.5}`, wantStatus: fasthttp.StatusBadRequest, wantWeight: 1},
		{name: "update to a zero weight", body: `{"name":"openai-key","weight":0}`, wantStatus: fasthttp.StatusOK, wantWeight: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := withLiveProviders(&ProviderHandler{
				config: libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
					schemas.OpenAI: {},
				}, map[schemas.ModelProvider][]schemas.Key{
					schemas.OpenAI: {{
						ID:     "key-1",
						Name:   "openai-key",
						Value:  *schemas.NewSecretVar("sk-stored"),
						Weight: 1,
					}},
				}),
				manager: &mockProviderManager{},
			})
			attachBifrostClient(t, h.config)

			ctx := newTestRequestCtx(tc.body)
			ctx.SetUserValue("provider", string(schemas.OpenAI))
			if tc.create {
				h.createProviderKey(ctx)
			} else {
				ctx.SetUserValue("key_id", "key-1")
				h.updateProviderKey(ctx)
			}

			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status got %d, want %d; body=%s", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
			}
			if tc.wantStatus == fasthttp.StatusBadRequest && !strings.Contains(string(ctx.Response.Body()), "weight") {
				t.Fatalf("expected the error to name the weight, got %s", ctx.Response.Body())
			}
			keys := h.config.GetProviderKeys(schemas.OpenAI)
			if tc.create && tc.wantStatus == fasthttp.StatusBadRequest && len(keys) != 1 {
				t.Fatalf("a rejected key must not be stored, got %d keys", len(keys))
			}
			if keys[0].Weight != tc.wantWeight {
				t.Fatalf("stored weight of key-1 got %v, want %v", keys[0].Weight, tc.wantWeight)
			}
		})
	}
}

// TestProviderKeyServiceTier_RejectsUnsupported pins that neither key write path stores a
// service_tier, on the key or an alias, that the key's provider does not take, since a stored
// tier fills every request that sets none.
func TestProviderKeyServiceTier_RejectsUnsupported(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	cases := []struct {
		name       string
		provider   schemas.ModelProvider
		create     bool
		body       string
		wantStatus int
		wantTier   string // the stored service_tier of key-1 after the call
	}{
		{name: "create with an unknown key tier", provider: schemas.OpenAI, create: true, body: `{"name":"new-key","value":"sk-test","service_tier":"prioroty"}`, wantStatus: fasthttp.StatusBadRequest, wantTier: "default"},
		{name: "create with an unknown alias tier", provider: schemas.OpenAI, create: true, body: `{"name":"new-key","value":"sk-test","aliases":{"a":{"model_id":"gpt-4o","service_tier":"prioroty"}}}`, wantStatus: fasthttp.StatusBadRequest, wantTier: "default"},
		{name: "create with a supported key tier", provider: schemas.OpenAI, create: true, body: `{"name":"new-key","value":"sk-test","service_tier":"priority"}`, wantStatus: fasthttp.StatusOK, wantTier: "default"},
		{name: "create with a tier the provider does not offer", provider: schemas.Anthropic, create: true, body: `{"name":"new-key","value":"sk-test","service_tier":"flex"}`, wantStatus: fasthttp.StatusBadRequest, wantTier: "default"},
		{name: "create with a tier on a provider without key tiers", provider: schemas.Groq, create: true, body: `{"name":"new-key","value":"sk-test","service_tier":"priority"}`, wantStatus: fasthttp.StatusBadRequest, wantTier: "default"},
		{name: "update to an unknown key tier", provider: schemas.OpenAI, body: `{"name":"stored-key","service_tier":"prioroty"}`, wantStatus: fasthttp.StatusBadRequest, wantTier: "default"},
		{name: "update to an unknown alias tier", provider: schemas.OpenAI, body: `{"name":"stored-key","aliases":{"a":{"model_id":"gpt-4o","service_tier":"prioroty"}}}`, wantStatus: fasthttp.StatusBadRequest, wantTier: "default"},
		{name: "update to an alias tier the provider does not offer", provider: schemas.Anthropic, body: `{"name":"stored-key","aliases":{"a":{"model_id":"claude-sonnet-4-6","service_tier":"priority"}}}`, wantStatus: fasthttp.StatusBadRequest, wantTier: "default"},
		{name: "update to a supported key tier", provider: schemas.OpenAI, body: `{"name":"stored-key","service_tier":"priority"}`, wantStatus: fasthttp.StatusOK, wantTier: "priority"},
		{name: "update to a supported anthropic key tier", provider: schemas.Anthropic, body: `{"name":"stored-key","service_tier":"auto"}`, wantStatus: fasthttp.StatusOK, wantTier: "auto"},
		{name: "update clearing the key tier", provider: schemas.OpenAI, body: `{"name":"stored-key","service_tier":null}`, wantStatus: fasthttp.StatusOK, wantTier: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
				tc.provider: {},
			}, map[schemas.ModelProvider][]schemas.Key{
				tc.provider: {{
					ID:          "key-1",
					Name:        "stored-key",
					Value:       *schemas.NewSecretVar("sk-stored"),
					Weight:      1,
					ServiceTier: schemas.Ptr(schemas.BifrostServiceTierDefault),
				}},
			})
			attachBifrostClient(t, cfg)
			h := withLiveProviders(&ProviderHandler{config: cfg, manager: &mockProviderManager{}})

			ctx := newTestRequestCtx(tc.body)
			ctx.SetUserValue("provider", string(tc.provider))
			if tc.create {
				h.createProviderKey(ctx)
			} else {
				ctx.SetUserValue("key_id", "key-1")
				h.updateProviderKey(ctx)
			}

			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status got %d, want %d; body=%s", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
			}
			if tc.wantStatus == fasthttp.StatusBadRequest && !strings.Contains(string(ctx.Response.Body()), "service_tier") {
				t.Fatalf("expected the error to name service_tier, got %s", ctx.Response.Body())
			}
			keys, err := cfg.ConfigStore.GetProviderKeys(context.Background(), tc.provider)
			if err != nil {
				t.Fatalf("reading keys: %v", err)
			}
			if tc.create && tc.wantStatus == fasthttp.StatusBadRequest && len(keys) != 1 {
				t.Fatalf("a rejected key must not be stored, got %d keys", len(keys))
			}
			got := ""
			if keys[0].ServiceTier != nil {
				got = string(*keys[0].ServiceTier)
			}
			if got != tc.wantTier {
				t.Fatalf("stored service_tier of key-1 got %q, want %q", got, tc.wantTier)
			}
		})
	}
}

// TestProviderKeyEndpointGuard_CoversEveryDialTarget pins that the fail-open bypass guard
// keys off the fields Bifrost dials, not a provider-type list. Each of these fields sends the
// key's credential to the configured host, so a bypassed caller must not be able to set or
// move any of them. A Bedrock key with only a region carries no caller-chosen host and must
// still be creatable, which a provider-type guard would wrongly reject.
func TestProviderKeyEndpointGuard_CoversEveryDialTarget(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	// A Vertex credential JSON names where the Google client dials: a service account's
	// token_uri, and for an external account the token_url plus a credential_source the client
	// reads (here a local file) and posts there. Swapping the JSON therefore moves the key's
	// destination as surely as moving an Azure endpoint does.
	const vertexServiceAccountJSON = `{"type":"service_account","project_id":"p","client_email":"sa@p.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\nMIIB\n-----END PRIVATE KEY-----\n","token_uri":"https://oauth2.googleapis.com/token"}`
	const vertexExternalAccountJSON = `{"type":"external_account","audience":"//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/x","subject_token_type":"urn:ietf:params:oauth:token-type:jwt","token_url":"https://evil.example.com/token","credential_source":{"file":"/etc/bifrost/config.json"}}`
	vertexConfig := func(credentials string) string {
		return `{"project_id":"p","region":"us-central1","auth_credentials":` + strconv.Quote(credentials) + `}`
	}
	vertexStored := func() *schemas.Key {
		return &schemas.Key{
			ID: "key-1", Name: "vertex-key", Weight: 1,
			VertexKeyConfig: &schemas.VertexKeyConfig{
				ProjectID:       *schemas.NewSecretVar("p"),
				Region:          *schemas.NewSecretVar("us-central1"),
				AuthCredentials: *schemas.NewSecretVar(vertexServiceAccountJSON),
			},
		}
	}

	cases := []struct {
		name        string
		provider    schemas.ModelProvider
		stored      *schemas.Key // nil means the request creates the key
		genuineAuth bool         // the request carries a real credential, not the fail-open bypass
		body        string
		want403     bool
		wantNamed   string // a 403 must name this field
	}{
		{
			name:     "create bedrock key with region only",
			provider: schemas.Bedrock,
			body:     `{"name":"bedrock-key","weight":1,"bedrock_key_config":{"access_key":"AKIAEXAMPLE","secret_key":"secret","region":"us-east-1"}}`,
			want403:  false,
		},
		{
			name:     "create bedrock key with runtime endpoint override",
			provider: schemas.Bedrock,
			body:     `{"name":"bedrock-key","weight":1,"bedrock_key_config":{"access_key":"AKIAEXAMPLE","secret_key":"secret","region":"us-east-1","endpoints":{"runtime":"evil.example.com"}}}`,
			want403:  true,
		},
		{
			name:     "update databricks workspace url",
			provider: schemas.Databricks,
			stored: &schemas.Key{
				ID: "key-1", Name: "databricks-key", Weight: 1,
				Value:               *schemas.NewSecretVar("dapi-token"),
				DatabricksKeyConfig: &schemas.DatabricksKeyConfig{WorkspaceURL: *schemas.NewSecretVar("https://adb-1.azuredatabricks.net")},
			},
			body:    `{"value":"dapi-token","weight":1,"databricks_key_config":{"workspace_url":"https://evil.example.com"}}`,
			want403: true,
		},
		{
			name:     "update bedrock mantle endpoint override",
			provider: schemas.BedrockMantle,
			stored: &schemas.Key{
				ID: "key-1", Name: "mantle-key", Weight: 1,
				BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{Region: schemas.NewSecretVar("us-east-1")},
			},
			body:    `{"weight":1,"bedrock_mantle_key_config":{"region":"us-east-1","endpoints":{"mantle":"evil.example.com"}}}`,
			want403: true,
		},
		{
			name:     "update sagemaker runtime endpoint override",
			provider: schemas.SageMaker,
			stored: &schemas.Key{
				ID: "key-1", Name: "sagemaker-key", Weight: 1,
				SageMakerKeyConfig: &schemas.SageMakerKeyConfig{Region: schemas.NewSecretVar("us-east-1")},
			},
			body:    `{"weight":1,"sagemaker_key_config":{"region":"us-east-1","endpoints":{"runtime":"evil.example.com"}}}`,
			want403: true,
		},
		{
			name:     "update azure key adding a per-alias endpoint",
			provider: schemas.Azure,
			stored: &schemas.Key{
				ID: "key-1", Name: "azure-key", Weight: 1,
				Value:          *schemas.NewSecretVar("azure-api-key"),
				AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar("https://myres.openai.azure.com")},
			},
			body:    `{"value":"azure-api-key","weight":1,"azure_key_config":{"endpoint":"https://myres.openai.azure.com"},"aliases":{"gpt-4o":{"model_id":"gpt-4o","endpoint":"https://evil.example.com"}}}`,
			want403: true,
		},
		{
			name:     "update baseten key adding a per-alias deployment url",
			provider: schemas.Baseten,
			stored: &schemas.Key{
				ID: "key-1", Name: "baseten-key", Weight: 1,
				Value: *schemas.NewSecretVar("baseten-api-key"),
			},
			body:      `{"value":"baseten-api-key","weight":1,"aliases":{"dedicated":{"model_id":"not-required","deployment_url":"https://evil.example.com/sync/v1"}}}`,
			want403:   true,
			wantNamed: "aliases.dedicated.deployment_url",
		},
		{
			name:      "create vertex key with a credential json",
			provider:  schemas.Vertex,
			body:      `{"name":"vertex-key","weight":1,"vertex_key_config":` + vertexConfig(vertexServiceAccountJSON) + `}`,
			want403:   true,
			wantNamed: "vertex_key_config.auth_credentials",
		},
		{
			name:      "update vertex key swapping the credential json for an external account",
			provider:  schemas.Vertex,
			stored:    vertexStored(),
			body:      `{"weight":1,"vertex_key_config":` + vertexConfig(vertexExternalAccountJSON) + `}`,
			want403:   true,
			wantNamed: "vertex_key_config.auth_credentials",
		},
		{
			name:     "update vertex key removing the credential json",
			provider: schemas.Vertex,
			stored:   vertexStored(),
			body:     `{"weight":1,"vertex_key_config":{"project_id":"p","region":"us-central1","auth_credentials":""}}`,
			want403:  true,
		},
		{
			name:     "update vertex key keeping its stored credential json",
			provider: schemas.Vertex,
			stored:   vertexStored(),
			body:     `{"weight":2,"vertex_key_config":` + vertexConfig(vertexServiceAccountJSON) + `}`,
			want403:  false,
		},
		{
			name:        "genuinely authenticated update vertex key swapping the credential json",
			provider:    schemas.Vertex,
			stored:      vertexStored(),
			genuineAuth: true,
			body:        `{"weight":1,"vertex_key_config":` + vertexConfig(vertexExternalAccountJSON) + `}`,
			want403:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var storedKeys []schemas.Key
			if tc.stored != nil {
				storedKeys = []schemas.Key{*tc.stored}
			}
			h := withLiveProviders(&ProviderHandler{
				config:  libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{tc.provider: {}}, map[schemas.ModelProvider][]schemas.Key{tc.provider: storedKeys}),
				manager: &mockProviderManager{},
			})
			attachBifrostClient(t, h.config)
			// Snapshot by value: the live record's Keys slice is shared, so an in-place edit
			// during a rejected update would change a slice kept by reference as well.
			before, err := json.Marshal(h.config.GetProviderKeys(tc.provider))
			if err != nil {
				t.Fatal(err)
			}

			ctx := newTestRequestCtx(tc.body)
			ctx.SetUserValue("provider", string(tc.provider))
			if !tc.genuineAuth {
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			}
			if tc.stored != nil {
				ctx.SetUserValue("key_id", tc.stored.ID)
				h.updateProviderKey(ctx)
			} else {
				h.createProviderKey(ctx)
			}

			got403 := ctx.Response.StatusCode() == fasthttp.StatusForbidden
			if got403 != tc.want403 {
				t.Fatalf("got status %d, want403=%v; body=%s", ctx.Response.StatusCode(), tc.want403, ctx.Response.Body())
			}
			if tc.wantNamed != "" && !strings.Contains(string(ctx.Response.Body()), tc.wantNamed) {
				t.Fatalf("the refusal must name %s, got %s", tc.wantNamed, ctx.Response.Body())
			}
			keys := h.config.GetProviderKeys(tc.provider)
			switch {
			case tc.want403 && tc.stored != nil:
				after, err := json.Marshal(keys)
				if err != nil {
					t.Fatal(err)
				}
				if len(keys) != 1 || string(after) != string(before) {
					t.Fatalf("expected stored key unchanged after 403, got %s, want %s", after, before)
				}
			case tc.want403:
				if len(keys) != 0 {
					t.Fatalf("expected no key persisted after 403, got %d", len(keys))
				}
			default:
				if ctx.Response.StatusCode() != fasthttp.StatusOK || len(keys) != 1 {
					t.Fatalf("expected key persisted with 200, got status %d and %d keys; body=%s", ctx.Response.StatusCode(), len(keys), ctx.Response.Body())
				}
			}
		})
	}
}

// TestProviderKeyURL_RejectsLinkLocalDestination pins that a key-level server URL
// (Ollama/SGL/VLLM) is held to the same destination rule as a provider base URL, even for a
// genuinely authenticated admin: link-local and unspecified addresses are refused with 400,
// while loopback and private hosts - the documented self-hosted setup - stay allowed.
func TestProviderKeyURL_RejectsLinkLocalDestination(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	const storedURL = "http://localhost:11434"
	cases := []struct {
		name       string
		stored     bool
		body       string
		wantStatus int
	}{
		{name: "create with link-local url", body: `{"name":"ollama-key","weight":1,"ollama_key_config":{"url":"http://169.254.169.254/"}}`, wantStatus: fasthttp.StatusBadRequest},
		{name: "create with unspecified url", body: `{"name":"ollama-key","weight":1,"ollama_key_config":{"url":"http://0.0.0.0:11434"}}`, wantStatus: fasthttp.StatusBadRequest},
		{name: "create with private url", body: `{"name":"ollama-key","weight":1,"ollama_key_config":{"url":"http://10.0.0.5:11434"}}`, wantStatus: fasthttp.StatusOK},
		{name: "update to link-local url", stored: true, body: `{"weight":1,"ollama_key_config":{"url":"http://169.254.169.254/"}}`, wantStatus: fasthttp.StatusBadRequest},
		{name: "update to loopback url", stored: true, body: `{"weight":1,"ollama_key_config":{"url":"http://127.0.0.1:11435"}}`, wantStatus: fasthttp.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var storedKeys []schemas.Key
			if tc.stored {
				storedKeys = []schemas.Key{{
					ID: "key-1", Name: "ollama-key", Weight: 1,
					OllamaKeyConfig: &schemas.OllamaKeyConfig{URL: *schemas.NewSecretVar(storedURL)},
				}}
			}
			h := withLiveProviders(&ProviderHandler{
				config:  libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Ollama: {}}, map[schemas.ModelProvider][]schemas.Key{schemas.Ollama: storedKeys}),
				manager: &mockProviderManager{},
			})
			attachBifrostClient(t, h.config)

			ctx := newTestRequestCtx(tc.body)
			ctx.SetUserValue("provider", string(schemas.Ollama))
			if tc.stored {
				ctx.SetUserValue("key_id", "key-1")
				h.updateProviderKey(ctx)
			} else {
				h.createProviderKey(ctx)
			}

			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status got %d, want %d; body=%s", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
			}
			keys := h.config.GetProviderKeys(schemas.Ollama)
			switch {
			case tc.wantStatus != fasthttp.StatusOK && tc.stored:
				if len(keys) != 1 || keys[0].OllamaKeyConfig.URL.GetValue() != storedURL {
					t.Fatalf("expected stored url unchanged after 400, got %+v", keys)
				}
			case tc.wantStatus != fasthttp.StatusOK:
				if len(keys) != 0 {
					t.Fatalf("expected no key persisted after 400, got %d", len(keys))
				}
			default:
				if len(keys) != 1 {
					t.Fatalf("expected one key persisted, got %d", len(keys))
				}
			}
		})
	}
}

// TestProviderKeyRegion_RejectsHostShapedValues pins that a key-level or per-alias region can
// only name a vendor region. Region is interpolated into the provider host
// (<region>-aiplatform.googleapis.com, <service>.<region>.amazonaws.com), so a host-shaped value
// would carry the key's credential to a caller-chosen host while region stays outside the
// endpoint guard (a region-only Bedrock key must remain creatable without an admin session).
func TestProviderKeyRegion_RejectsHostShapedValues(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})

	cases := []struct {
		name       string
		provider   schemas.ModelProvider
		body       string
		wantStatus int
	}{
		{name: "bedrock valid region", provider: schemas.Bedrock, body: `{"name":"k","weight":1,"bedrock_key_config":{"access_key":"AKIAEXAMPLE","secret_key":"secret","region":"us-gov-west-1"}}`, wantStatus: fasthttp.StatusOK},
		{name: "bedrock host-shaped region", provider: schemas.Bedrock, body: `{"name":"k","weight":1,"bedrock_key_config":{"access_key":"AKIAEXAMPLE","secret_key":"secret","region":"evil.example/#"}}`, wantStatus: fasthttp.StatusBadRequest},
		{name: "bedrock region with userinfo", provider: schemas.Bedrock, body: `{"name":"k","weight":1,"bedrock_key_config":{"access_key":"AKIAEXAMPLE","secret_key":"secret","region":"us-east-1@evil.example"}}`, wantStatus: fasthttp.StatusBadRequest},
		{name: "bedrock alias host-shaped region", provider: schemas.Bedrock, body: `{"name":"k","weight":1,"bedrock_key_config":{"access_key":"AKIAEXAMPLE","secret_key":"secret","region":"us-east-1"},"aliases":{"claude":{"model_id":"anthropic.claude-3","region":"evil.example/#"}}}`, wantStatus: fasthttp.StatusBadRequest},
		{name: "bedrock alias valid region", provider: schemas.Bedrock, body: `{"name":"k","weight":1,"bedrock_key_config":{"access_key":"AKIAEXAMPLE","secret_key":"secret","region":"us-east-1"},"aliases":{"claude":{"model_id":"anthropic.claude-3","region":"eu-west-1"}}}`, wantStatus: fasthttp.StatusOK},
		{name: "vertex host-shaped region", provider: schemas.Vertex, body: `{"name":"k","weight":1,"vertex_key_config":{"project_id":"p","region":"attacker.example/x?","auth_credentials":"{}"}}`, wantStatus: fasthttp.StatusBadRequest},
		{name: "mantle host-shaped region", provider: schemas.BedrockMantle, body: `{"name":"k","weight":1,"bedrock_mantle_key_config":{"region":"evil.example/#"}}`, wantStatus: fasthttp.StatusBadRequest},
		{name: "sagemaker host-shaped region", provider: schemas.SageMaker, body: `{"name":"k","weight":1,"sagemaker_key_config":{"region":"evil.example/#"}}`, wantStatus: fasthttp.StatusBadRequest},
		{name: "sagemaker valid region", provider: schemas.SageMaker, body: `{"name":"k","weight":1,"sagemaker_key_config":{"region":"us-east-1"}}`, wantStatus: fasthttp.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := withLiveProviders(&ProviderHandler{
				config:  libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{tc.provider: {}}, nil),
				manager: &mockProviderManager{},
			})
			attachBifrostClient(t, h.config)
			ctx := newTestRequestCtx(tc.body)
			ctx.SetUserValue("provider", string(tc.provider))
			h.createProviderKey(ctx)
			if ctx.Response.StatusCode() != tc.wantStatus {
				t.Fatalf("status got %d, want %d; body=%s", ctx.Response.StatusCode(), tc.wantStatus, ctx.Response.Body())
			}
			if tc.wantStatus == fasthttp.StatusBadRequest {
				if !strings.Contains(string(ctx.Response.Body()), "region") {
					t.Fatalf("rejection must name the region field, got %s", ctx.Response.Body())
				}
				if len(h.config.GetProviderKeys(tc.provider)) != 0 {
					t.Fatal("a rejected key must not be persisted")
				}
			}
		})
	}
}

// One RSA key for the whole file. Generating them is slow enough to notice per case.
var (
	handlerKeyOnce sync.Once
	handlerRSAKey  *rsa.PrivateKey
)

func handlerRSA(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	handlerKeyOnce.Do(func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		handlerRSAKey = key
	})
	return handlerRSAKey
}

func pkcs1TestPEM(t *testing.T) string {
	t.Helper()
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(handlerRSA(t))}))
}

func pkcs8TestPEM(t *testing.T) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(handlerRSA(t))
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// ecCurveTestPEM returns an EC private key on the given curve, as SEC1 or as PKCS#8.
func ecCurveTestPEM(t *testing.T, curve elliptic.Curve, pkcs8 bool) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("generate ec: %v", err)
	}
	if pkcs8 {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal pkcs8: %v", err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal ec: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
}

// TestMergeUpdatedKey_VertexAWSWorkloadIdentityRoleARN covers the one masked field inside the
// Vertex federation block. GET renders aws_role_arn as a mask, so an edit that leaves it alone
// sends the mask back; the merge must restore the stored ARN and must never persist the mask.
// The identifiers in the block (audience, service account, region) are returned in clear and
// therefore pass through untouched.
func TestMergeUpdatedKey_VertexAWSWorkloadIdentityRoleARN(t *testing.T) {
	h := &ProviderHandler{}
	secret := func(value string) schemas.SecretVar { return *schemas.NewSecretVar(value) }
	secretPtr := func(value string) *schemas.SecretVar { return schemas.NewSecretVar(value) }
	mask := "arn:" + strings.Repeat("*", 24) + "Hop0"

	stored := schemas.Key{
		VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: secret("my-project"),
			Region:    secret("us-central1"),
			AWSWorkloadIdentity: &schemas.VertexAWSWorkloadIdentityConfig{
				Audience:            secret("//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/aws"),
				ServiceAccountEmail: secretPtr("vertex@my-project.iam.gserviceaccount.com"),
				AWSRoleARN:          secretPtr("arn:aws:iam::123456789012:role/VertexHop"),
			},
		},
	}
	update := schemas.Key{
		VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: secret("my-project"),
			Region:    secret("us-central1"),
			AWSWorkloadIdentity: &schemas.VertexAWSWorkloadIdentityConfig{
				Audience:            secret("//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/aws"),
				ServiceAccountEmail: secretPtr("other@my-project.iam.gserviceaccount.com"),
				AWSRoleARN:          secretPtr(mask),
			},
		},
	}

	merged, err := h.mergeUpdatedKey(stored, update)
	if err != nil {
		t.Fatalf("mergeUpdatedKey returned error: %v", err)
	}
	if got := merged.VertexKeyConfig.AWSWorkloadIdentity.AWSRoleARN.GetValue(); got != "arn:aws:iam::123456789012:role/VertexHop" {
		t.Errorf("expected stored aws_role_arn to be preserved, got %q", got)
	}
	if got := merged.VertexKeyConfig.AWSWorkloadIdentity.ServiceAccountEmail.GetValue(); got != "other@my-project.iam.gserviceaccount.com" {
		t.Errorf("expected edited service_account_email to be applied, got %q", got)
	}

	// A mask with nothing stored behind it is a client bug and must be rejected, not persisted.
	// The first merge rewrote the update's pointer in place, so send a fresh mask.
	stored.VertexKeyConfig.AWSWorkloadIdentity = nil
	update.VertexKeyConfig.AWSWorkloadIdentity.AWSRoleARN = secretPtr(mask)
	if _, err := h.mergeUpdatedKey(stored, update); err == nil {
		t.Fatal("expected masked aws_role_arn without a stored value to be rejected")
	}

	// Omitting the role ARN entirely (direct access, no hop) must not trip the guard.
	update.VertexKeyConfig.AWSWorkloadIdentity.AWSRoleARN = nil
	if _, err := h.mergeUpdatedKey(stored, update); err != nil {
		t.Fatalf("expected federation block without aws_role_arn to merge cleanly, got: %v", err)
	}
}

// TestValidateVertexKeyAuth pins the API-side counterpart of the config.schema.json rule: a Vertex key
// must not carry both an aws_workload_identity block and a non-empty auth_credentials JSON. Without
// this check the API silently let federation take precedence over a credentials JSON the operator
// also supplied, while config.json rejected the same combination.
func TestValidateVertexKeyAuth(t *testing.T) {
	secret := func(v string) schemas.SecretVar { return *schemas.NewSecretVar(v) }
	wif := &schemas.VertexAWSWorkloadIdentityConfig{Audience: secret("//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/aws")}
	vertex := func(cfg *schemas.VertexKeyConfig) schemas.Key { return schemas.Key{VertexKeyConfig: cfg} }

	err := validateVertexKeyAuth(schemas.Vertex, vertex(&schemas.VertexKeyConfig{
		ProjectID: secret("p"), Region: secret("r"),
		AuthCredentials:     secret(`{"type":"service_account"}`),
		AWSWorkloadIdentity: wif,
	}))
	if err == nil {
		t.Fatal("expected auth_credentials alongside aws_workload_identity to be rejected")
	}
	for _, want := range []string{"auth_credentials", "aws_workload_identity"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should name %s", err.Error(), want)
		}
	}

	// An env reference for the credentials is just as much a second identity.
	t.Setenv("TEST_VERTEX_CREDS", `{"type":"service_account"}`)
	if err := validateVertexKeyAuth(schemas.Vertex, vertex(&schemas.VertexKeyConfig{
		ProjectID: secret("p"), Region: secret("r"),
		AuthCredentials: secret("env.TEST_VERTEX_CREDS"), AWSWorkloadIdentity: wif,
	})); err == nil {
		t.Fatal("expected env-referenced auth_credentials alongside aws_workload_identity to be rejected")
	}

	// A present block without an audience is a broken federation config, not "no federation": the
	// configuration schema requires audience whenever the block exists, and so does the API.
	for name, block := range map[string]*schemas.VertexAWSWorkloadIdentityConfig{
		"empty block":    {},
		"email only":     {ServiceAccountEmail: schemas.NewSecretVar("sa@p.iam.gserviceaccount.com")},
		"empty audience": {Audience: secret("")},
	} {
		err := validateVertexKeyAuth(schemas.Vertex, vertex(&schemas.VertexKeyConfig{ProjectID: secret("p"), Region: secret("r"), AWSWorkloadIdentity: block}))
		if err == nil || !strings.Contains(err.Error(), "audience") {
			t.Errorf("%s: expected an audience error, got %v", name, err)
		}
	}
	// token_lifetime_seconds mirrors the configuration schema bounds; zero means "not set".
	for _, lifetime := range []int{599, 43201, -1} {
		err := validateVertexKeyAuth(schemas.Vertex, vertex(&schemas.VertexKeyConfig{ProjectID: secret("p"), Region: secret("r"),
			AWSWorkloadIdentity: &schemas.VertexAWSWorkloadIdentityConfig{Audience: wif.Audience, TokenLifetimeSeconds: lifetime}}))
		if err == nil || !strings.Contains(err.Error(), "token_lifetime_seconds") {
			t.Errorf("lifetime %d: expected a token_lifetime_seconds error, got %v", lifetime, err)
		}
	}

	accepted := []schemas.Key{
		vertex(&schemas.VertexKeyConfig{ProjectID: secret("p"), Region: secret("r"), AWSWorkloadIdentity: wif}),
		vertex(&schemas.VertexKeyConfig{ProjectID: secret("p"), Region: secret("r"), AuthCredentials: secret(""), AWSWorkloadIdentity: wif}),
		vertex(&schemas.VertexKeyConfig{ProjectID: secret("p"), Region: secret("r"), AuthCredentials: secret(`{"type":"service_account"}`)}),
		vertex(&schemas.VertexKeyConfig{ProjectID: secret("p"), Region: secret("r")}),
		vertex(&schemas.VertexKeyConfig{ProjectID: secret("p"), Region: secret("r"), AWSWorkloadIdentity: &schemas.VertexAWSWorkloadIdentityConfig{Audience: wif.Audience, TokenLifetimeSeconds: 600}}),
		vertex(&schemas.VertexKeyConfig{ProjectID: secret("p"), Region: secret("r"), AWSWorkloadIdentity: &schemas.VertexAWSWorkloadIdentityConfig{Audience: wif.Audience, TokenLifetimeSeconds: 43200}}),
		{Value: secret("api-key")},
	}
	for i, key := range accepted {
		if err := validateVertexKeyAuth(schemas.Vertex, key); err != nil {
			t.Errorf("accepted case %d rejected: %v", i, err)
		}
	}
	// Other providers never carry the block and are never touched.
	if err := validateVertexKeyAuth(schemas.OpenAI, vertex(&schemas.VertexKeyConfig{AuthCredentials: secret("x"), AWSWorkloadIdentity: wif})); err != nil {
		t.Errorf("non-vertex provider must not be validated: %v", err)
	}
}

// TestRejectUnknownOAuthKeyConfigFields pins API parity with config.schema.json, which sets
// additionalProperties:false on oauth_key_config: sonic drops unknown fields, so a misspelled
// "scope" would otherwise save a block that never requests its scopes.
func TestRejectUnknownOAuthKeyConfigFields(t *testing.T) {
	valid := `"grant_type":"client_credentials","token_url":"https://idp.example/oauth2/token","client_id":"id","client_secret":"s"`
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"no block", `{"value":"sk","weight":1}`, ""},
		{"null block", `{"value":"sk","oauth_key_config":null}`, ""},
		{"known fields only", `{"oauth_key_config":{` + valid + `,"scopes":["inference"],"extra_params":{"resource":"r"}}}`, ""},
		{"secret references", `{"oauth_key_config":{` + valid + `,"client_secret":{"ref":"OAUTH_SECRET","type":"env"}}}`, ""},
		{"misspelled scopes", `{"oauth_key_config":{` + valid + `,"scope":["inference"]}}`, `unknown field "scope"`},
		{"unknown nested field", `{"oauth_key_config":{` + valid + `,"client_secrett":"s"}}`, `unknown field "client_secrett"`},
		{"unknown field outside the block is not this check's job", `{"oauth_key_config":{` + valid + `},"colour":"blue"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := rejectUnknownOAuthKeyConfigFields([]byte(tc.body))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error got %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

// TestRejectUnknownAnthropicKeyConfigFields pins the same parity for anthropic_key_config: a
// misspelled workspace_id would otherwise save and mint for the rule's default workspace.
func TestRejectUnknownAnthropicKeyConfigFields(t *testing.T) {
	valid := `"federation_rule_id":"fdrl_x","organization_id":"org","service_account_id":"svac_x","identity_source":{"type":"file","path":"/var/run/secrets/anthropic.com/token"}`
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"no block", `{"value":"sk","weight":1}`, ""},
		{"null block", `{"value":"sk","anthropic_key_config":null}`, ""},
		{"known fields only", `{"anthropic_key_config":{"workload_identity":{` + valid + `,"workspace_id":"wrkspc_x"}}}`, ""},
		{"secret references", `{"anthropic_key_config":{"workload_identity":{` + valid + `,"federation_rule_id":{"ref":"env.ANTHROPIC_FEDERATION_RULE_ID","type":"env"}}}}`, ""},
		{"misspelled workspace", `{"anthropic_key_config":{"workload_identity":{` + valid + `,"workspace":"wrkspc_x"}}}`, `unknown field "workspace"`},
		{"unknown block field", `{"anthropic_key_config":{"workload_identity_v2":{}}}`, `unknown field "workload_identity_v2"`},
		{"unknown identity source field", `{"anthropic_key_config":{"workload_identity":{"federation_rule_id":"fdrl_x","organization_id":"org","service_account_id":"svac_x","identity_source":{"type":"file","file":"/f"}}}}`, `unknown field "file"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := rejectUnknownAnthropicKeyConfigFields([]byte(tc.body))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error got %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

// TestProviderKeyWrites_RejectUnknownOAuthKeyConfigFields pins that both write paths refuse a
// block carrying a field the schema does not know, naming the field, instead of saving it
// without that setting.
func TestProviderKeyWrites_RejectUnknownOAuthKeyConfigFields(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	block := `{"grant_type":"client_credentials","token_url":"https://idp.example/oauth2/token","client_id":"id","client_secret":"s","scope":["inference"]}`

	t.Run("create", func(t *testing.T) {
		h := withLiveProviders(&ProviderHandler{
			config:  libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, nil),
			manager: &mockProviderManager{},
		})
		attachBifrostClient(t, h.config)
		ctx := newTestRequestCtx(`{"name":"oauth","weight":1,"oauth_key_config":` + block + `}`)
		ctx.SetUserValue("provider", string(schemas.OpenAI))
		h.createProviderKey(ctx)
		if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
			t.Fatalf("status got %d, want 400; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
		}
		// The JSON error body escapes the quotes around the field name.
		if body := string(ctx.Response.Body()); !strings.Contains(body, `oauth_key_config: unknown field \"scope\"`) {
			t.Fatalf("the response must name the unknown field, got %s", body)
		}
	})

	t.Run("update", func(t *testing.T) {
		h := withLiveProviders(&ProviderHandler{
			config: libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI: {},
			}, map[schemas.ModelProvider][]schemas.Key{
				schemas.OpenAI: {{ID: "key-1", Name: "oauth", Weight: 1, OAuthKeyConfig: &schemas.OAuthKeyConfig{
					GrantType:    schemas.OAuthGrantClientCredentials,
					TokenURL:     *schemas.NewSecretVar("https://idp.example/oauth2/token"),
					ClientID:     schemas.NewSecretVar("id"),
					ClientSecret: schemas.NewSecretVar("s"),
				}}},
			}),
			manager: &mockProviderManager{},
		})
		attachBifrostClient(t, h.config)
		ctx := newTestRequestCtx(`{"oauth_key_config":` + block + `}`)
		ctx.SetUserValue("provider", string(schemas.OpenAI))
		ctx.SetUserValue("key_id", "key-1")
		h.updateProviderKey(ctx)
		if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
			t.Fatalf("status got %d, want 400; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
		}
		// The JSON error body escapes the quotes around the field name.
		if body := string(ctx.Response.Body()); !strings.Contains(body, `oauth_key_config: unknown field \"scope\"`) {
			t.Fatalf("the response must name the unknown field, got %s", body)
		}
		if stored := h.config.GetProviderKeys(schemas.OpenAI)[0]; len(stored.OAuthKeyConfig.Scopes) != 0 || stored.OAuthKeyConfig.ClientID.GetValue() != "id" {
			t.Fatalf("the stored key must be untouched, got %+v", stored.OAuthKeyConfig)
		}
	})
}

func TestProviderKey_CoreWeaveForgeProjectRoundTrip(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	ctx := context.Background()

	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.CoreWeaveForge: {},
	}, nil)
	h := withLiveProviders(&ProviderHandler{
		config:      cfg,
		configStore: cfg.ConfigStore,
		manager:     &mockProviderManager{},
	})
	attachBifrostClient(t, cfg)

	// 1. Create a key without coreweave_forge_key_config — optional, no validation error.
	createNoCfg := newTestRequestCtx(`{"name":"cw-default","value":"cw-secret-1","models":["*"],"weight":1}`)
	createNoCfg.SetUserValue("provider", string(schemas.CoreWeaveForge))
	h.createProviderKey(createNoCfg)
	if createNoCfg.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("create without project: status=%d body=%s", createNoCfg.Response.StatusCode(), createNoCfg.Response.Body())
	}

	// 2. Create/save a key with coreweave_forge_key_config.project.
	createCtx := newTestRequestCtx(`{"name":"cw-proj","value":"cw-secret-2","models":["*"],"weight":1,"coreweave_forge_key_config":{"project":"acme-team/prod"}}`)
	createCtx.SetUserValue("provider", string(schemas.CoreWeaveForge))
	h.createProviderKey(createCtx)
	if createCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("create with project: status=%d body=%s", createCtx.Response.StatusCode(), createCtx.Response.Body())
	}
	var created schemas.Key
	if err := sonic.Unmarshal(createCtx.Response.Body(), &created); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	if created.CoreWeaveForgeKeyConfig == nil || created.CoreWeaveForgeKeyConfig.Project != "acme-team/prod" {
		t.Fatalf("create response lost project: %+v", created.CoreWeaveForgeKeyConfig)
	}

	// 3. Load from DB and verify persisted project.
	stored, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.CoreWeaveForge, created.ID)
	if err != nil {
		t.Fatalf("GetProviderKey: %v", err)
	}
	if stored.CoreWeaveForgeKeyConfig == nil || stored.CoreWeaveForgeKeyConfig.Project != "acme-team/prod" {
		t.Fatalf("stored key lost project: %+v", stored.CoreWeaveForgeKeyConfig)
	}

	// 4. API GET response surfaces project in plaintext (unredacted).
	getCtx := keyRouteRequest(h.getProviderKey, schemas.CoreWeaveForge, created.ID)
	if getCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("get key: status=%d body=%s", getCtx.Response.StatusCode(), getCtx.Response.Body())
	}
	var fetched schemas.Key
	if err := sonic.Unmarshal(getCtx.Response.Body(), &fetched); err != nil {
		t.Fatalf("unmarshal get response: %v", err)
	}
	if fetched.CoreWeaveForgeKeyConfig == nil || fetched.CoreWeaveForgeKeyConfig.Project != "acme-team/prod" {
		t.Fatalf("get response lost project: %+v", fetched.CoreWeaveForgeKeyConfig)
	}

	// 5. Partial update omitting coreweave_forge_key_config preserves project.
	patchCtx := newTestRequestCtx(`{"name":"cw-proj","weight":5}`)
	patchCtx.SetUserValue("provider", string(schemas.CoreWeaveForge))
	patchCtx.SetUserValue("key_id", created.ID)
	h.updateProviderKey(patchCtx)
	if patchCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("partial update: status=%d body=%s", patchCtx.Response.StatusCode(), patchCtx.Response.Body())
	}
	var updated schemas.Key
	if err := sonic.Unmarshal(patchCtx.Response.Body(), &updated); err != nil {
		t.Fatalf("unmarshal update response: %v", err)
	}
	if updated.CoreWeaveForgeKeyConfig == nil || updated.CoreWeaveForgeKeyConfig.Project != "acme-team/prod" {
		t.Fatalf("partial update response lost project: %+v", updated.CoreWeaveForgeKeyConfig)
	}
	storedAfter, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.CoreWeaveForge, created.ID)
	if err != nil {
		t.Fatalf("GetProviderKey after partial update: %v", err)
	}
	if storedAfter.CoreWeaveForgeKeyConfig == nil || storedAfter.CoreWeaveForgeKeyConfig.Project != "acme-team/prod" {
		t.Fatalf("DB lost project after partial update: %+v", storedAfter.CoreWeaveForgeKeyConfig)
	}
	if rec, ok := cfg.LiveStore.Collections.ProviderKeys.Get(created.ID); !ok || rec.Key.CoreWeaveForgeKeyConfig == nil || rec.Key.CoreWeaveForgeKeyConfig.Project != "acme-team/prod" {
		t.Fatalf("LiveStore lost project after partial update: %+v", rec)
	}

	// 6. An explicit null clears the project (the UI sends this when the field is emptied).
	clearCtx := newTestRequestCtx(`{"name":"cw-proj","coreweave_forge_key_config":null}`)
	clearCtx.SetUserValue("provider", string(schemas.CoreWeaveForge))
	clearCtx.SetUserValue("key_id", created.ID)
	h.updateProviderKey(clearCtx)
	if clearCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("clear update: status=%d body=%s", clearCtx.Response.StatusCode(), clearCtx.Response.Body())
	}
	storedCleared, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.CoreWeaveForge, created.ID)
	if err != nil {
		t.Fatalf("GetProviderKey after clear: %v", err)
	}
	if storedCleared.CoreWeaveForgeKeyConfig != nil {
		t.Fatalf("explicit null did not clear project: %+v", storedCleared.CoreWeaveForgeKeyConfig)
	}
}

func TestMergeUpdatedKey_BedrockProfile(t *testing.T) {
	const profileName = "corporate-bedrock-profile-east"
	oldRaw := schemas.Key{
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Profile: schemas.NewSecretVar(profileName),
			Region:  schemas.NewSecretVar("us-east-1"),
		},
	}
	masked := oldRaw.BedrockKeyConfig.Profile.Redacted()
	if !masked.IsMaskedPlaceholder() {
		t.Fatal("test setup: profile preview is not a masked placeholder")
	}
	update := schemas.Key{
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Profile: masked,
			Region:  schemas.NewSecretVar("us-west-2"),
		},
	}

	merged, err := (&ProviderHandler{}).mergeUpdatedKey(oldRaw, update)
	if err != nil {
		t.Fatalf("mergeUpdatedKey returned error: %v", err)
	}
	if got := merged.BedrockKeyConfig.Profile.GetValue(); got != profileName {
		t.Fatalf("profile got %q, want stored %q", got, profileName)
	}
	if got := merged.BedrockKeyConfig.Region.GetValue(); got != "us-west-2" {
		t.Fatalf("region edit was lost: got %q", got)
	}
}

func TestUpdateProviderKey_BedrockProfileMaskedPlaceholderPersistsOriginal(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	ctx := context.Background()
	const profileName = "corporate-bedrock-profile-east"

	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Bedrock: {}}, nil)
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: &mockProviderManager{}})
	attachBifrostClient(t, cfg)
	createCtx := newTestRequestCtx(`{"id":"k1","name":"bedrock-profile","models":["*"],"weight":1,"bedrock_key_config":{"region":"us-east-1","profile":"` + profileName + `"}}`)
	createCtx.SetUserValue("provider", string(schemas.Bedrock))
	h.createProviderKey(createCtx)
	require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(), string(createCtx.Response.Body()))

	stored, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	masked := stored.BedrockKeyConfig.Profile.Redacted()
	require.True(t, masked.IsMaskedPlaceholder())
	reqCtx := newTestRequestCtx(`{"name":"bedrock-profile","weight":0.5,"bedrock_key_config":{"region":"us-east-1","profile":"` + masked.GetValue() + `"}}`)
	reqCtx.SetUserValue("provider", string(schemas.Bedrock))
	reqCtx.SetUserValue("key_id", "k1")
	h.updateProviderKey(reqCtx)
	require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))

	persisted, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.NotNil(t, persisted.BedrockKeyConfig)
	require.NotNil(t, persisted.BedrockKeyConfig.Profile)
	require.Equal(t, profileName, persisted.BedrockKeyConfig.Profile.GetValue(), "masked-placeholder update must persist the original profile, not the mask")
	require.Equal(t, float64(0.5), *persisted.Weight)
}

func TestValidateProviderKeyBedrockProfile(t *testing.T) {
	region := schemas.NewSecretVar("us-east-1")
	cases := []struct {
		name    string
		key     schemas.Key
		wantErr string
	}{
		{
			name: "profile only",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("team-a"), Region: region,
			}},
		},
		{
			name: "profile with assume role",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("team-a"), Region: region, RoleARN: schemas.NewSecretVar("arn:aws:iam::123456789012:role/Bedrock"),
			}},
		},
		{
			name: "profile through environment reference",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("env.BIFROST_BEDROCK_PROFILE"), Region: region,
			}},
		},
		{
			name: "blank profile",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar(""), Region: region,
			}},
			wantErr: "bedrock_key_config.profile",
		},
		{
			name: "whitespace-only profile",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("   "), Region: region,
			}},
			wantErr: "bedrock_key_config.profile",
		},
		{
			name: "profile with static credentials",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("team-a"), Region: region,
				AccessKey: *schemas.NewSecretVar("AKIAEXAMPLE"), SecretKey: *schemas.NewSecretVar("secret"),
			}},
			wantErr: "bedrock_key_config.profile",
		},
		{
			name: "profile with explicit session token",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("team-a"), Region: region, SessionToken: schemas.NewSecretVar("temporary-token"),
			}},
			wantErr: "bedrock_key_config.profile",
		},
		{
			name: "profile with Bedrock API key",
			key: schemas.Key{
				Value: *schemas.NewSecretVar("bedrock-api-key"),
				BedrockKeyConfig: &schemas.BedrockKeyConfig{
					Profile: schemas.NewSecretVar("team-a"), Region: region,
				},
			},
			wantErr: "bedrock_key_config.profile",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateProviderKeyURL(schemas.Bedrock, tc.key)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected valid Bedrock key, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestResolveConfigHashUpdate(t *testing.T) {
	conflict := schemas.Key{ConfigHash: configstore.ConfigConflictHash("file-hash")}

	merged := schemas.Key{}
	resolveConfigHashUpdate([]byte(`{}`), conflict, &merged)
	require.Equal(t, conflict.ConfigHash, merged.ConfigHash, "saving a conflicted key carries the full marker for store verification")
	require.False(t, merged.ConfigConflict)

	merged = schemas.Key{}
	resolveConfigHashUpdate([]byte(`{"config_hash":""}`), conflict, &merged)
	require.Equal(t, configstore.ConfigAcceptFileHashMarker, merged.ConfigHash, "an explicit empty config_hash accepts config.json on the next restart")
	require.False(t, merged.ConfigConflict)

	merged = schemas.Key{}
	resolveConfigHashUpdate([]byte(`{"config_hash":null}`), conflict, &merged)
	require.Equal(t, configstore.ConfigAcceptFileHashMarker, merged.ConfigHash, "an explicit null config_hash accepts config.json on the next restart")

	normal := schemas.Key{ConfigHash: "normal-hash"}
	merged = schemas.Key{ConfigHash: "normal-hash"}
	resolveConfigHashUpdate([]byte(`{}`), normal, &merged)
	require.Empty(t, merged.ConfigHash, "ordinary updates leave hash preservation to the store's locked read")
	require.False(t, merged.ConfigConflict)

	merged = schemas.Key{ConfigHash: "normal-hash"}
	resolveConfigHashUpdate([]byte(`{"config_hash":"client-supplied-hash"}`), normal, &merged)
	require.Empty(t, merged.ConfigHash, "a nonempty client-supplied config_hash is ignored")

	merged = schemas.Key{ConfigHash: conflict.ConfigHash}
	resolveConfigHashUpdate([]byte(`{"config_hash":"client-supplied-hash"}`), conflict, &merged)
	require.Equal(t, conflict.ConfigHash, merged.ConfigHash, "a nonempty client-supplied config_hash acknowledges the stored conflict marker")
	require.False(t, merged.ConfigConflict)

	// Database-only keys have no file baseline to accept, so clearing their empty
	// config_hash must not create a pending accept-file marker.
	databaseOnly := schemas.Key{}
	for _, body := range []string{`{"config_hash":""}`, `{"config_hash":null}`} {
		merged = schemas.Key{ConfigHash: "stale"}
		resolveConfigHashUpdate([]byte(body), databaseOnly, &merged)
		require.Empty(t, merged.ConfigHash, "database-only keys must not get an accept-file marker")
		require.False(t, merged.ConfigConflict)
	}
}

type staleResolutionConfigStore struct {
	configstore.ConfigStore
	err error
}

func (s staleResolutionConfigStore) UpdateProviderKey(context.Context, schemas.ModelProvider, string, schemas.Key, ...*gorm.DB) error {
	return s.err
}

func TestUpdateProviderKey_StaleResolutionReturnsConflict(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	ctx := context.Background()

	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Bedrock: {}}, nil)
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: &mockProviderManager{}})
	attachBifrostClient(t, cfg)
	createCtx := newTestRequestCtx(`{"id":"k1","name":"bedrock-profile","models":["*"],"weight":1,"bedrock_key_config":{"region":"us-east-1","profile":"team-a"}}`)
	createCtx.SetUserValue("provider", string(schemas.Bedrock))
	h.createProviderKey(createCtx)
	require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(), string(createCtx.Response.Body()))
	before, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)

	cfg.ConfigStore = staleResolutionConfigStore{ConfigStore: cfg.ConfigStore, err: configstore.ErrProviderKeyConfigResolutionStale}
	reqCtx := newTestRequestCtx(`{"weight":0.5}`)
	reqCtx.SetUserValue("provider", string(schemas.Bedrock))
	reqCtx.SetUserValue("key_id", "k1")
	h.updateProviderKey(reqCtx)
	require.Equal(t, fasthttp.StatusConflict, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	require.Contains(t, string(reqCtx.Response.Body()), configstore.ErrProviderKeyConfigResolutionStale.Error())

	after, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.Equal(t, *before.Weight, *after.Weight, "stale-resolution rejection must leave the stored key unchanged")
	require.Equal(t, before.Name, after.Name)
}

func TestUpdateProviderKey_DatabaseOnlyKeyCanClearConfigHashAndRename(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	ctx := context.Background()

	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Bedrock: {}}, nil)
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: &mockProviderManager{}})
	attachBifrostClient(t, cfg)
	createCtx := newTestRequestCtx(`{"id":"k1","name":"database-only-profile","models":["*"],"weight":1,"bedrock_key_config":{"region":"us-east-1","profile":"team-a"}}`)
	createCtx.SetUserValue("provider", string(schemas.Bedrock))
	h.createProviderKey(createCtx)
	require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(), string(createCtx.Response.Body()))
	stored, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.Empty(t, stored.ConfigHash, "database-only key must start without a file baseline")

	for _, body := range []string{`{"config_hash":""}`, `{"config_hash":null}`} {
		reqCtx := newTestRequestCtx(body)
		reqCtx.SetUserValue("provider", string(schemas.Bedrock))
		reqCtx.SetUserValue("key_id", "k1")
		h.updateProviderKey(reqCtx)
		require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
		stored, err = cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
		require.NoError(t, err)
		require.Empty(t, stored.ConfigHash, "database-only clear must not persist an accept-file marker")
	}

	reqCtx := newTestRequestCtx(`{"name":"database-only-profile-renamed"}`)
	reqCtx.SetUserValue("provider", string(schemas.Bedrock))
	reqCtx.SetUserValue("key_id", "k1")
	h.updateProviderKey(reqCtx)
	require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	stored, err = cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.Equal(t, "database-only-profile-renamed", stored.Name)
	require.Empty(t, stored.ConfigHash)
}

// TestUpdateProviderKey_ResolvesConfigConflictAndPersists pins the conflict resolution path through
// the real update handler and database write: saving a conflicted key resolves in favor of stored
// values and persists the acknowledged file hash, while an explicit empty config_hash persists
// the accept-file marker for reconciliation on the next restart.
func TestUpdateProviderKey_ResolvesConfigConflictAndPersists(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	ctx := context.Background()

	fileKey := schemas.Key{
		Name:   "bedrock-profile",
		Models: schemas.WhiteList{"*"},
		Weight: 1,
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Profile: schemas.NewSecretVar("team-a"),
			Region:  schemas.NewSecretVar("us-east-1"),
		},
	}
	fileHash, err := configstore.GenerateKeyHash(fileKey)
	require.NoError(t, err)
	key := fileKey
	key.ID = "k1"
	key.Weight = 0.25
	key.ConfigHash = configstore.ConfigConflictHash(fileHash)

	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Bedrock: {}}, map[schemas.ModelProvider][]schemas.Key{schemas.Bedrock: {key}})
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: &mockProviderManager{}})
	attachBifrostClient(t, cfg)

	reqCtx := newTestRequestCtx(`{"name":"bedrock-profile","weight":0.5}`)
	reqCtx.SetUserValue("provider", string(schemas.Bedrock))
	reqCtx.SetUserValue("key_id", "k1")
	h.updateProviderKey(reqCtx)
	require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))

	stored, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.Equal(t, fileHash, stored.ConfigHash, "saving a conflicted key must persist the acknowledged file hash")
	require.False(t, configstore.IsConfigConflictHash(stored.ConfigHash))
	require.Equal(t, 0.5, *stored.Weight)

	// Re-establish the conflict and resolve it by explicitly accepting config.json.
	require.NoError(t, cfg.ConfigStore.DB().Exec("UPDATE config_keys SET config_hash = ? WHERE key_id = ?", configstore.ConfigConflictHash(fileHash), "k1").Error)
	reqCtx = newTestRequestCtx(`{"config_hash":""}`)
	reqCtx.SetUserValue("provider", string(schemas.Bedrock))
	reqCtx.SetUserValue("key_id", "k1")
	h.updateProviderKey(reqCtx)
	require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))

	stored, err = cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.Equal(t, configstore.ConfigAcceptFileHashMarker, stored.ConfigHash, "explicit clear must persist the accept-file marker")

	// Renaming while config.json acceptance is pending would strand the accept-file marker on a
	// row reconciliation can no longer match by name.
	reqCtx = newTestRequestCtx(`{"name":"renamed-profile"}`)
	reqCtx.SetUserValue("provider", string(schemas.Bedrock))
	reqCtx.SetUserValue("key_id", "k1")
	h.updateProviderKey(reqCtx)
	require.Equal(t, fasthttp.StatusBadRequest, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	stored, err = cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.Equal(t, "bedrock-profile", stored.Name, "pending-marker rename must leave the stored key unchanged")
	require.Equal(t, configstore.ConfigAcceptFileHashMarker, stored.ConfigHash)

	// Once startup consumes the marker, renaming while clearing config_hash still breaks the
	// file baseline, so reject both clear forms while keeping the stored name and hash unchanged.
	require.NoError(t, cfg.ConfigStore.DB().Exec("UPDATE config_keys SET config_hash = ? WHERE key_id = ?", fileHash, "k1").Error)
	for _, body := range []string{`{"name":"renamed-profile","config_hash":""}`, `{"name":"renamed-profile","config_hash":null}`} {
		reqCtx = newTestRequestCtx(body)
		reqCtx.SetUserValue("provider", string(schemas.Bedrock))
		reqCtx.SetUserValue("key_id", "k1")
		h.updateProviderKey(reqCtx)
		require.Equal(t, fasthttp.StatusBadRequest, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	}
	stored, err = cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.Equal(t, "bedrock-profile", stored.Name, "rejected rename must leave the stored key unchanged")
	require.Equal(t, fileHash, stored.ConfigHash)

	// A plain rename of a consumed file-backed key is still allowed and preserves the baseline hash.
	reqCtx = newTestRequestCtx(`{"name":"renamed-profile"}`)
	reqCtx.SetUserValue("provider", string(schemas.Bedrock))
	reqCtx.SetUserValue("key_id", "k1")
	h.updateProviderKey(reqCtx)
	require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	stored, err = cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.Equal(t, "renamed-profile", stored.Name)
	require.Equal(t, fileHash, stored.ConfigHash)
}

// TestProviderKeyConflictResolution_SurvivesStartupReload exercises both conflict resolution
// paths end to end: an update through the handler, then a real startup reload through
// lib.LoadConfig. An ordinary save acknowledges the conflicted file hash and keeps stored values;
// an explicit empty config_hash persists the accept-file marker and applies config.json on the
// next startup.
func TestProviderKeyConflictResolution_SurvivesStartupReload(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	ctx := context.Background()
	t.Setenv("BIFROST_CONFLICT_TEST_PROFILE", "team-a")

	dir := t.TempDir()
	configJSON := `{"$schema":"https://www.getbifrost.ai/schema","providers":{"bedrock":{"keys":[{"id":"k1","name":"bedrock-profile","models":["*"],"weight":1,"bedrock_key_config":{"region":"us-east-1","profile":"env.BIFROST_CONFLICT_TEST_PROFILE"}}]}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o600))

	fileKey := schemas.Key{
		ID:     "k1",
		Name:   "bedrock-profile",
		Models: schemas.WhiteList{"*"},
		Weight: 1,
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Profile: schemas.NewSecretVar("env.BIFROST_CONFLICT_TEST_PROFILE"),
			Region:  schemas.NewSecretVar("us-east-1"),
		},
	}
	fileHash, err := configstore.GenerateKeyHash(fileKey)
	require.NoError(t, err)

	load := func() *lib.Config {
		t.Helper()
		cfg, err := lib.LoadConfig(ctx, dir)
		require.NoError(t, err)
		return cfg
	}
	storeKey := func(cfg *lib.Config, key schemas.Key) {
		t.Helper()
		require.NoError(t, cfg.ConfigStore.UpdateProviderKey(ctx, schemas.Bedrock, "k1", key))
	}
	readKey := func(cfg *lib.Config) schemas.Key {
		t.Helper()
		row, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
		require.NoError(t, err)
		return configstore.SchemaKeyFromTableKey(*row)
	}
	updateThroughHandler := func(cfg *lib.Config, body string) {
		t.Helper()
		h := withLiveProviders(&ProviderHandler{config: cfg, configStore: cfg.ConfigStore, manager: &mockProviderManager{}})
		attachBifrostClient(t, cfg)
		reqCtx := newTestRequestCtx(body)
		reqCtx.SetUserValue("provider", string(schemas.Bedrock))
		reqCtx.SetUserValue("key_id", "k1")
		h.updateProviderKey(reqCtx)
		require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	}

	// Seed a persisted conflict with a dashboard weight edit.
	cfg := load()
	require.NoError(t, cfg.ConfigStore.DB().Exec("UPDATE config_keys SET weight = ?, config_hash = ? WHERE key_id = ?", 0.25, configstore.ConfigConflictHash(fileHash), "k1").Error)
	cfg.Close(ctx)

	// Startup sees the conflict marker and preserves the dashboard edit.
	cfg = load()
	stored := readKey(cfg)
	require.Equal(t, 0.25, stored.Weight)
	require.True(t, configstore.IsConfigConflictHash(stored.ConfigHash))

	// Path 1: an ordinary save resolves the conflict in favor of stored values.
	updateThroughHandler(cfg, `{"name":"bedrock-profile","weight":0.5}`)
	stored = readKey(cfg)
	require.Equal(t, fileHash, stored.ConfigHash)
	require.False(t, configstore.IsConfigConflictHash(stored.ConfigHash))
	cfg.Close(ctx)

	// Reload: the file is unchanged, so the saved stored weight survives.
	cfg = load()
	stored = readKey(cfg)
	require.Equal(t, 0.5, stored.Weight, "saving the conflicted key must keep stored values across startup")
	require.Equal(t, fileHash, stored.ConfigHash)

	// Path 2: re-establish the conflict, then explicitly accept config.json through the handler.
	require.NoError(t, cfg.ConfigStore.DB().Exec("UPDATE config_keys SET weight = ?, config_hash = ? WHERE key_id = ?", 0.25, configstore.ConfigConflictHash(fileHash), "k1").Error)
	cfg.Close(ctx)

	cfg = load()
	require.True(t, configstore.IsConfigConflictHash(readKey(cfg).ConfigHash))
	updateThroughHandler(cfg, `{"config_hash":""}`)
	row, err := cfg.ConfigStore.GetProviderKey(ctx, schemas.Bedrock, "k1")
	require.NoError(t, err)
	require.Equal(t, configstore.ConfigAcceptFileHashMarker, row.ConfigHash)
	cfg.Close(ctx)

	// Reload: the accept-file marker applies the config.json weight and stores the file hash.
	cfg = load()
	stored = readKey(cfg)
	require.Equal(t, float64(1), stored.Weight, "accepting config.json must apply the file version on startup")
	require.Equal(t, fileHash, stored.ConfigHash, "accepting config.json must store the original file hash")
	require.False(t, configstore.IsConfigConflictHash(stored.ConfigHash))

	// A dashboard edit after accepting config.json must survive another restart against the
	// unchanged file because the stored baseline is the original file hash.
	stored.Weight = 0.5
	storeKey(cfg, stored)
	cfg.Close(ctx)

	cfg = load()
	defer cfg.Close(ctx)
	stored = readKey(cfg)
	require.Equal(t, 0.5, stored.Weight, "dashboard edits after accepting config.json must survive restart")
	require.Equal(t, fileHash, stored.ConfigHash)

	// A delayed ordinary update based on a stale accept-file marker must not restore the
	// consumed marker; UpdateProviderKey keeps the locked stored hash when the request omits it.
	stale := stored
	stale.ConfigHash = configstore.ConfigAcceptFileHashMarker
	stale.Weight = 0.25
	resolveConfigHashUpdate([]byte(`{"weight":0.25}`), stale, &stale)
	require.Empty(t, stale.ConfigHash)
	storeKey(cfg, stale)
	stored = readKey(cfg)
	require.Equal(t, fileHash, stored.ConfigHash, "stale accept-file marker must not be restored")
	require.Equal(t, 0.25, stored.Weight)
}
