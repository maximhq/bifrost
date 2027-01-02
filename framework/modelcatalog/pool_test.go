package modelcatalog

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/maximhq/bifrost/core/providers/elevenlabs"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
)

func TestGetModelsForProvider_VLLMServedName(t *testing.T) {
	mc := catalogForTest(t, nil)
	key := schemas.Key{
		ID:                "pinned",
		Models:            schemas.WhiteList{"*"},
		BlacklistedModels: schemas.BlackList{"blocked"},
		Aliases: schemas.KeyAliases{
			"wrong-target": {ModelID: "alias-b"},
			"blocked":      {ModelID: "alias-a"},
		},
		VLLMKeyConfig: &schemas.VLLMKeyConfig{ModelName: "alias-a"},
	}
	other := schemas.Key{
		ID: "other", Models: schemas.WhiteList{"alias-c", "blocked"},
		VLLMKeyConfig: &schemas.VLLMKeyConfig{ModelName: "alias-c"},
	}
	mc.SetKeyConfigForProvider(schemas.VLLM, []schemas.Key{key, other})
	mc.UpsertLive(schemas.VLLM, key.ID, false, []string{"alias-a"})
	mc.UpsertLive(schemas.VLLM, key.ID, true, []string{"alias-a", "alias-b"})

	got := mc.GetModelsForProvider(schemas.VLLM)
	slices.Sort(got)
	if want := []string{"alias-a", "alias-c"}; !slices.Equal(got, want) {
		t.Errorf("filtered catalog with wildcard = %v, want %v", got, want)
	}

	key.Models = schemas.WhiteList{"alias-a", "alias-b", "wrong-target", "blocked"}
	mc.SetKeyConfigForProvider(schemas.VLLM, []schemas.Key{key, other})
	got = mc.GetModelsForProvider(schemas.VLLM)
	slices.Sort(got)
	if want := []string{"alias-a", "alias-c"}; !slices.Equal(got, want) {
		t.Errorf("filtered catalog with explicit allowlist = %v, want %v", got, want)
	}
	if got, want := mc.GetUnfilteredModelsForProvider(schemas.VLLM), []string{"alias-a", "alias-b"}; !slices.Equal(got, want) {
		t.Errorf("unfiltered catalog = %v, want %v", got, want)
	}

	other.Models = schemas.WhiteList{"*"}
	other.VLLMKeyConfig = nil
	mc.SetKeyConfigForProvider(schemas.VLLM, []schemas.Key{key, other})
	mc.InvalidateLive(schemas.VLLM, key.ID)
	// Simulate a cached response that predates the first key's served-name pin.
	mc.UpsertLive(schemas.VLLM, key.ID, false, []string{"alias-a", "alias-b"})
	mc.UpsertLive(schemas.VLLM, other.ID, false, []string{"alias-c"})
	if got, want := mc.GetModelsForProvider(schemas.VLLM), []string{"alias-a", "alias-c"}; !slices.Equal(got, want) {
		t.Errorf("filtered catalog with unpinned sibling = %v, want %v", got, want)
	}
	if slices.Contains(mc.GetProvidersForModel("alias-b"), schemas.VLLM) {
		t.Error("catalog resolved alias-b through the unpinned sibling before it discovered alias-b")
	}

	mc.UpsertLive(schemas.VLLM, other.ID, false, []string{"alias-b", "alias-c"})
	if got, want := mc.GetModelsForProvider(schemas.VLLM), []string{"alias-a", "alias-b", "alias-c"}; !slices.Equal(got, want) {
		t.Errorf("filtered catalog after sibling discovery = %v, want %v", got, want)
	}
	if !slices.Contains(mc.GetProvidersForModel("alias-b"), schemas.VLLM) {
		t.Error("catalog did not resolve alias-b after the sibling discovered it")
	}
}

func TestGetProvidersForModel_VLLMPartialDiscovery(t *testing.T) {
	mc := catalogForTest(t, nil)
	mc.SetKeyConfigForProvider(schemas.VLLM, []schemas.Key{
		{ID: "a", Models: schemas.WhiteList{"*"}, VLLMKeyConfig: &schemas.VLLMKeyConfig{ModelName: "alias-a"}},
		{ID: "b", Models: schemas.WhiteList{"*"}, VLLMKeyConfig: &schemas.VLLMKeyConfig{ModelName: "alias-b"}},
	})
	if !slices.Contains(mc.GetProvidersForModel("alias-a"), schemas.VLLM) {
		t.Fatal("configured alias-a did not resolve before discovery")
	}

	// Each key publishes its filtered and unfiltered responses independently.
	mc.UpsertLive(schemas.VLLM, "b", false, []string{"alias-b"})
	if !slices.Contains(mc.GetProvidersForModel("alias-a"), schemas.VLLM) {
		t.Error("key b's filtered response revoked key a's configured name")
	}
	if got, want := mc.GetModelsForProvider(schemas.VLLM), []string{"alias-b"}; !slices.Equal(got, want) {
		t.Errorf("partial catalog = %v, want %v", got, want)
	}
	if slices.Contains(mc.GetProvidersForModel("unlisted"), schemas.VLLM) {
		t.Error("configured wildcard keys resolved an unrelated name")
	}
}

func TestGetModelsForProvider_VLLMDatasheetFallbackAfterFiltering(t *testing.T) {
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"old-model": {"provider":"vllm","mode":"chat","base_model":"old-model","is_deprecated":true},
		"current-model": {"provider":"vllm","mode":"chat","base_model":"current-model"}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}
	ds := datasheetForTest(t, nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}
	mc := catalogWithDatasheetForTest(t, ds)
	mc.SetKeyConfigForProvider(schemas.VLLM, []schemas.Key{
		{ID: "pinned", Models: schemas.WhiteList{"*"}, VLLMKeyConfig: &schemas.VLLMKeyConfig{ModelName: "current-model"}},
		{ID: "unrestricted", Models: schemas.WhiteList{"*"}},
	})

	mc.UpsertLive(schemas.VLLM, "pinned", false, []string{"stale-model"})
	if got, want := mc.GetModelsForProvider(schemas.VLLM), []string{"current-model", "old-model"}; !slices.Equal(got, want) {
		t.Errorf("catalog after rejecting all live rows = %v, want %v", got, want)
	}

	mc.UpsertLive(schemas.VLLM, "unrestricted", false, []string{"live-model", "old-model"})
	if got, want := mc.GetModelsForProvider(schemas.VLLM), []string{"live-model", "old-model"}; !slices.Equal(got, want) {
		t.Errorf("catalog with eligible live rows = %v, want %v", got, want)
	}
}

func elevenlabsScribeCatalog(tb testing.TB) *ModelCatalog {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "pricing.json")
	pricing := []byte(`{
		"elevenlabs/scribe_v1": {"provider":"elevenlabs","mode":"audio_transcription","base_model":"scribe_v1"},
		"elevenlabs/scribe_v1_experimental": {"provider":"elevenlabs","mode":"audio_transcription","base_model":"scribe_v1_experimental"},
		"elevenlabs/scribe_v2": {"provider":"elevenlabs","mode":"audio_transcription","base_model":"scribe_v2"},
		"elevenlabs/eleven_turbo_v2_5": {"provider":"elevenlabs","mode":"audio_speech","base_model":"eleven_turbo_v2_5"},
		"openai/gpt-4o-mini": {"provider":"openai","mode":"chat","base_model":"gpt-4o-mini"}
	}`)
	if err := os.WriteFile(path, pricing, 0o600); err != nil {
		tb.Fatal(err)
	}
	ds := datasheetForTest(tb, nil, nil, datasheet.Config{URL: "file://" + path})
	if err := ds.LoadFromURLIntoMemory(tb.Context()); err != nil {
		tb.Fatal(err)
	}
	return catalogWithDatasheetForTest(tb, ds)
}

// A successful TTS-only live listing must not remove callable Scribe models
// from the effective catalog that wildcard virtual-key authorization uses.
func TestGetModelsForProvider_ElevenlabsScribe(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed schemas.WhiteList
		blocked schemas.BlackList
		want    []string
	}{
		{"wildcard", schemas.WhiteList{"*"}, nil, []string{"eleven_turbo_v2_5", "scribe_v1", "scribe_v1_experimental", "scribe_v2"}},
		{"explicit scribe", schemas.WhiteList{"scribe_v2"}, nil, []string{"scribe_v2"}},
		{"tts only", schemas.WhiteList{"eleven_turbo_v2_5"}, nil, []string{"eleven_turbo_v2_5"}},
		{"empty denies all", schemas.WhiteList{}, nil, []string{}},
		{"blacklist wins", schemas.WhiteList{"*"}, schemas.BlackList{"scribe_v2"}, []string{"eleven_turbo_v2_5", "scribe_v1", "scribe_v1_experimental"}},
		{"regex allow", schemas.WhiteList{"regex:^scribe_.*$"}, nil, []string{"scribe_v1", "scribe_v1_experimental", "scribe_v2"}},
		{"regex block", schemas.WhiteList{"*"}, schemas.BlackList{"regex:^scribe_.*$"}, []string{"eleven_turbo_v2_5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := elevenlabsScribeCatalog(t)
			key := schemas.Key{ID: "key-1", Models: tc.allowed, BlacklistedModels: tc.blocked}
			mc.SetKeyConfigForProvider(schemas.Elevenlabs, []schemas.Key{key})
			upstream := elevenlabs.ElevenlabsListModelsResponse{{ModelID: "eleven_turbo_v2_5", Name: "Turbo"}}
			mc.UpsertLiveFromResponse(schemas.Elevenlabs, key.ID, true,
				upstream.ToBifrostListModelsResponse(schemas.Elevenlabs, key.Models, key.BlacklistedModels, nil, true))
			mc.UpsertLiveFromResponse(schemas.Elevenlabs, key.ID, false,
				upstream.ToBifrostListModelsResponse(schemas.Elevenlabs, key.Models, key.BlacklistedModels, nil, false))
			got := mc.GetModelsForProvider(schemas.Elevenlabs)
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("effective catalog = %v, want %v", got, tc.want)
			}
			for _, model := range []string{"eleven_turbo_v2_5", "scribe_v1", "scribe_v1_experimental", "scribe_v2", "nonexistent-scribe", "gpt-4o-mini"} {
				want := slices.Contains(tc.want, model)
				if allowed := mc.IsModelAllowedForProvider(schemas.Elevenlabs, model, nil, nil, schemas.WhiteList{"*"}); allowed != want {
					t.Errorf("wildcard authorization for %s = %t, want %t", model, allowed, want)
				}
			}
			// The management view is unfiltered, not an authorization grant.
			if !slices.Contains(mc.GetUnfilteredModelsForProvider(schemas.Elevenlabs), "scribe_v2") {
				t.Error("Scribe missing from unfiltered management catalog")
			}
			mc.UpsertLive(schemas.OpenAI, "openai-key", false, []string{"gpt-4o-mini"})
			if mc.IsModelAllowedForProvider(schemas.OpenAI, "scribe_v2", nil, nil, schemas.WhiteList{"*"}) {
				t.Error("ElevenLabs Scribe must not be granted on OpenAI")
			}
		})
	}
}

// Key-config updates invalidate the composed catalog without changing upstream
// discovery. A stale wildcard memo must not authorize a newly restricted key.
func TestElevenlabsScribeCatalogReconcilesKeyChanges(t *testing.T) {
	mc := elevenlabsScribeCatalog(t)
	mc.UpsertLive(schemas.Elevenlabs, "key-1", false, []string{"eleven_turbo_v2_5"})
	for _, tc := range []struct {
		allowed schemas.WhiteList
		blocked schemas.BlackList
		want    bool
	}{
		{schemas.WhiteList{"*"}, nil, true},
		{schemas.WhiteList{"eleven_turbo_v2_5"}, nil, false},
		{schemas.WhiteList{"*"}, nil, true},
		{schemas.WhiteList{"*"}, schemas.BlackList{"scribe_v2"}, false},
	} {
		mc.SetKeyConfigForProvider(schemas.Elevenlabs, []schemas.Key{{ID: "key-1", Models: tc.allowed, BlacklistedModels: tc.blocked}})
		if got := mc.IsModelAllowedForProvider(schemas.Elevenlabs, "scribe_v2", nil, nil, schemas.WhiteList{"*"}); got != tc.want {
			t.Fatalf("authorization after key update = %t, want %t", got, tc.want)
		}
	}
}

func BenchmarkElevenlabsScribeWildcardAuthorization(b *testing.B) {
	mc := elevenlabsScribeCatalog(b)
	mc.SetKeyConfigForProvider(schemas.Elevenlabs, []schemas.Key{{ID: "key-1", Models: schemas.WhiteList{"*"}}})
	mc.UpsertLive(schemas.Elevenlabs, "key-1", false, []string{"eleven_turbo_v2_5"})
	allowed := schemas.WhiteList{"*"}
	for _, model := range []string{"scribe_v2", "eleven_turbo_v2_5"} {
		b.Run(model, func(b *testing.B) {
			_ = mc.IsModelAllowedForProvider(schemas.Elevenlabs, model, nil, nil, allowed)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_ = mc.IsModelAllowedForProvider(schemas.Elevenlabs, model, nil, nil, allowed)
			}
		})
	}
}

// TestUpsertLiveFromResponse_NilRespIsNoop guards the API surface: handing a
// nil response into UpsertLiveFromResponse must not clear an existing cache
// entry by storing an empty slice. Without the early-return, extractModelIDs
// would return nil and the live store would publish an empty model list,
// silently removing the provider's previously-fetched models from routing.
func TestUpsertLiveFromResponse_NilRespIsNoop(t *testing.T) {
	mc := catalogForTest(t, nil)
	mc.UpsertLive(schemas.OpenAI, "k1", false, []string{"gpt-4o", "o1"})

	mc.UpsertLiveFromResponse(schemas.OpenAI, "k1", false, nil)

	got := mc.GetModelsForProvider(schemas.OpenAI)
	slices.Sort(got)
	want := []string{"gpt-4o", "o1"}
	if !slices.Equal(got, want) {
		t.Errorf("after UpsertLiveFromResponse(nil), GetModelsForProvider = %v, want %v (entry must survive nil resp)", got, want)
	}
}

// TestUpsertLiveFromResponse_PopulatesFromResponse covers the happy path:
// extractModelIDs strips the owning provider prefix and the resulting bare
// names land in the live cache for GetModelsForProvider.
func TestUpsertLiveFromResponse_PopulatesFromResponse(t *testing.T) {
	mc := catalogForTest(t, nil)
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "openai/gpt-4o"},
			{ID: "openai/o1"},
		},
	}
	mc.UpsertLiveFromResponse(schemas.OpenAI, "k1", false, resp)

	got := mc.GetModelsForProvider(schemas.OpenAI)
	slices.Sort(got)
	want := []string{"gpt-4o", "o1"}
	if !slices.Equal(got, want) {
		t.Errorf("GetModelsForProvider = %v, want %v", got, want)
	}
}

// TestGetUnfilteredModelsForProvider_UsesDatabricksPricing verifies the management catalog
// still returns Databricks models when the provider intentionally publishes no live models.
func TestGetUnfilteredModelsForProvider_UsesDatabricksPricing(t *testing.T) {
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"databricks/databricks-pricing-model": {
			"provider":"databricks",
			"mode":"chat",
			"base_model":"pricing-model"
		}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}

	ds := datasheetForTest(t, nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}
	mc := catalogWithDatasheetForTest(t, ds)
	mc.UpsertLive(schemas.Databricks, "key-1", true, []string{})

	got := mc.GetUnfilteredModelsForProvider(schemas.Databricks)
	want := []string{"databricks-pricing-model"}
	if !slices.Equal(got, want) {
		t.Errorf("GetUnfilteredModelsForProvider(Databricks) = %v, want %v", got, want)
	}
}

// TestGetModelsForProvider_DatabricksUnionsDatasheetWithAliases verifies that live alias entries
// do not shadow the datasheet, which stays the source of Databricks' callable models.
func TestGetModelsForProvider_DatabricksUnionsDatasheetWithAliases(t *testing.T) {
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"databricks/databricks-pricing-model": {
			"provider":"databricks",
			"mode":"chat",
			"base_model":"pricing-model"
		}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}

	ds := datasheetForTest(t, nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}
	mc := catalogWithDatasheetForTest(t, ds)
	mc.UpsertLive(schemas.Databricks, "key-1", false, []string{"my-claude"})

	got := mc.GetModelsForProvider(schemas.Databricks)
	want := []string{"databricks-pricing-model", "my-claude"}
	if !slices.Equal(got, want) {
		t.Errorf("GetModelsForProvider(Databricks) = %v, want %v", got, want)
	}
}

// TestGetModelsForProvider_TypesafeUnionsDatasheetVersions verifies that a Jev
// version the datasheet knows but Typesafe's /v1/models leaves out still reaches
// the filtered catalog the decision-model picker reads, and that a key's allowed
// models still narrow it.
func TestGetModelsForProvider_TypesafeUnionsDatasheetVersions(t *testing.T) {
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"typesafe/jev-1.14.0": {"provider":"typesafe","mode":"decisions","base_model":"jev-1.14.0"},
		"typesafe/jev-1.16.0": {"provider":"typesafe","mode":"decisions","base_model":"jev-1.16.0"}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}
	ds := datasheetForTest(t, nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}
	// api.typesafe.ai lists only the aliases.
	live := []string{"jev-latest", "jev-preview"}

	for _, tc := range []struct {
		name    string
		allowed schemas.WhiteList
		want    []string
	}{
		{"wildcard key gets the unlisted versions", schemas.WhiteList{"*"}, []string{"jev-1.14.0", "jev-1.16.0", "jev-latest", "jev-preview"}},
		{"restricted key keeps them out", schemas.WhiteList{"jev-latest"}, []string{"jev-latest", "jev-preview"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := catalogWithDatasheetForTest(t, ds)
			mc.SetKeyConfigForProvider(schemas.Typesafe, []schemas.Key{{ID: "key-1", Models: tc.allowed}})
			mc.UpsertLive(schemas.Typesafe, "key-1", false, live)

			got := mc.GetModelsForProvider(schemas.Typesafe)
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("GetModelsForProvider(Typesafe) = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGetUnfilteredModelsForProvider_CloudflareUsesListModelsOnly verifies the
// unfiltered Cloudflare catalog is its live /models response alone. The datasheet
// carries the same Workers AI models under other ID shapes, which would otherwise
// show up as duplicates in the allowed models dropdown.
func TestGetUnfilteredModelsForProvider_CloudflareUsesListModelsOnly(t *testing.T) {
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"cloudflare/@cf/meta/llama-3.1-8b-instruct-fp8": {"provider":"cloudflare","mode":"chat","base_model":"llama-3.1-8b-instruct"},
		"cloudflare/workers-ai/@cf/meta/llama-3.1-8b-instruct-fp8": {"provider":"cloudflare","mode":"chat","base_model":"llama-3.1-8b-instruct"},
		"cloudflare/clef": {"provider":"cloudflare","mode":"chat","base_model":"clef"}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}
	ds := datasheetForTest(t, nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}
	mc := catalogWithDatasheetForTest(t, ds)
	live := []string{"@cf/cloudflare/clef", "@cf/meta/llama-3.1-8b-instruct-fp8"}
	mc.UpsertLive(schemas.Cloudflare, "k1", true, live)

	if got := mc.GetUnfilteredModelsForProvider(schemas.Cloudflare); !slices.Equal(got, live) {
		t.Errorf("GetUnfilteredModelsForProvider(Cloudflare) = %v, want %v", got, live)
	}
}

// TestAliasNamesForProvider pins which alias names a listing may suggest; the raw catalog stays free of them.
func TestAliasNamesForProvider(t *testing.T) {
	disabled := false
	aliases := func(names ...string) schemas.KeyAliases {
		out := schemas.KeyAliases{}
		for _, name := range names {
			out[name] = schemas.AliasConfig{ModelID: "unlisted-target"}
		}
		return out
	}
	for _, tc := range []struct {
		name string
		keys []schemas.Key
		want []string
	}{
		{"no keys", nil, nil},
		{"unlisted target", []schemas.Key{{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: aliases("zeta", "alpha")}}, []string{"alpha", "zeta"}},
		{"shared by two keys", []schemas.Key{
			{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: aliases("alpha")},
			{ID: "k2", Models: schemas.WhiteList{"*"}, Aliases: aliases("alpha", "beta")},
		}, []string{"alpha", "beta"}},
		{"pattern alias", []schemas.Key{{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: aliases("alpha", "regex:claude-.*")}}, []string{"alpha"}},
		{"disabled key", []schemas.Key{
			{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: aliases("alpha")},
			{ID: "k2", Models: schemas.WhiteList{"*"}, Enabled: &disabled, Aliases: aliases("hidden")},
		}, []string{"alpha"}},
		{"outside the allow list", []schemas.Key{{ID: "k1", Models: schemas.WhiteList{"alpha"}, Aliases: aliases("alpha", "beta")}}, []string{"alpha"}},
		{"deny all", []schemas.Key{{ID: "k1", Models: schemas.WhiteList{}, Aliases: aliases("alpha")}}, nil},
		{"blocked on its own key, beside an unrestricted key", []schemas.Key{
			{ID: "k1", Models: schemas.WhiteList{"*"}, BlacklistedModels: schemas.BlackList{"beta"}, Aliases: aliases("alpha", "beta")},
			{ID: "k2", Models: schemas.WhiteList{"*"}},
		}, []string{"alpha"}},
		{"outside its own key's allow list, beside an unrestricted key", []schemas.Key{
			{ID: "k1", Models: schemas.WhiteList{"alpha"}, Aliases: aliases("alpha", "beta")},
			{ID: "k2", Models: schemas.WhiteList{"*"}},
		}, []string{"alpha"}},
		{"key that blocks everything", []schemas.Key{
			{ID: "k1", Models: schemas.WhiteList{"*"}, BlacklistedModels: schemas.BlackList{"*"}, Aliases: aliases("alpha")},
			{ID: "k2", Models: schemas.WhiteList{"*"}, Aliases: aliases("beta")},
		}, []string{"beta"}},
		{"blocked", []schemas.Key{{ID: "k1", Models: schemas.WhiteList{"*"}, BlacklistedModels: schemas.BlackList{"beta"}, Aliases: aliases("alpha", "beta")}}, []string{"alpha"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc, _ := NewTestCatalog(nil)
			mc.SetKeyConfigForProvider(schemas.Bedrock, tc.keys)
			mc.UpsertLive(schemas.Bedrock, "k1", true, []string{"listed-model"})

			got := mc.AliasNamesForProvider(schemas.Bedrock)
			if !slices.Equal(got, tc.want) {
				t.Errorf("AliasNamesForProvider = %v, want %v", got, tc.want)
			}
			effective := mc.GetModelsForProvider(schemas.Bedrock)
			for _, alias := range tc.want {
				if !slices.Contains(effective, alias) {
					t.Errorf("GetModelsForProvider = %v, want it to list alias %q", effective, alias)
				}
			}
			if unfiltered := mc.GetUnfilteredModelsForProvider(schemas.Bedrock); !slices.Equal(unfiltered, []string{"listed-model"}) {
				t.Errorf("GetUnfilteredModelsForProvider = %v, want [listed-model]", unfiltered)
			}
		})
	}
}

func TestGetModelsForProvider_IncludesDeprecatedDatasheetModelsWhenLiveExists(t *testing.T) {
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"deprecated-model": {"provider":"openai","mode":"chat","base_model":"deprecated-model","is_deprecated":true},
		"current-model": {"provider":"openai","mode":"chat","base_model":"current-model"}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}

	ds := datasheetForTest(t, nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}
	mc := catalogWithDatasheetForTest(t, ds)
	mc.UpsertLive(schemas.OpenAI, "k1", false, []string{"live-model"})

	got := mc.GetModelsForProvider(schemas.OpenAI)
	slices.Sort(got)
	want := []string{"deprecated-model", "live-model"}
	if !slices.Equal(got, want) {
		t.Errorf("GetModelsForProvider = %v, want %v", got, want)
	}
}

// deprecatedDatasheet returns a datasheet.Store loaded from a temp pricing
// file containing one deprecated model and one current model, both openai.
func deprecatedDatasheet(t *testing.T) *datasheet.Store {
	t.Helper()
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"deprecated-model": {"provider":"openai","mode":"chat","base_model":"deprecated-model","is_deprecated":true},
		"current-model": {"provider":"openai","mode":"chat","base_model":"current-model"}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}
	ds := datasheetForTest(t, nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}
	return ds
}

// TestGetModelsForProvider_DeprecatedDatasheetModelsRespectAllowBlock pins the
// allow/block gating that appendAllowedDatasheetModels applies to deprecated
// datasheet models once a live entry exists. The unrestricted path is covered
// by TestGetModelsForProvider_IncludesDeprecatedDatasheetModelsWhenLiveExists;
// these sub-tests cover the keyconfig-restricted branches.
func TestGetModelsForProvider_DeprecatedDatasheetModelsRespectAllowBlock(t *testing.T) {
	tests := []struct {
		name string
		keys []schemas.Key
		want []string
	}{
		{
			// deprecated-model sits in the keyconfig blocklist → excluded even
			// though the key otherwise allows everything (wildcard).
			name: "blocklisted deprecated model is excluded",
			keys: []schemas.Key{
				{ID: "k1", Enabled: ptrBool(true), Models: schemas.WhiteList{"*"}, BlacklistedModels: schemas.BlackList{"deprecated-model"}},
			},
			want: []string{"live-model"},
		},
		{
			// explicit allowlist omits deprecated-model → excluded.
			name: "deprecated model absent from allowlist is excluded",
			keys: []schemas.Key{
				{ID: "k1", Enabled: ptrBool(true), Models: schemas.WhiteList{"live-model"}},
			},
			want: []string{"live-model"},
		},
		{
			// explicit allowlist names deprecated-model → included.
			name: "deprecated model present in allowlist is included",
			keys: []schemas.Key{
				{ID: "k1", Enabled: ptrBool(true), Models: schemas.WhiteList{"live-model", "deprecated-model"}},
			},
			want: []string{"deprecated-model", "live-model"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			liveModels, kc := stateStoresForTest(t)
			kc.Replace(map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: tt.keys})
			mc := &ModelCatalog{
				datasheet: deprecatedDatasheet(t),
				live:      liveModels,
				keyconf:   kc,
				done:      make(chan struct{}),
			}
			withTestCaches(t, mc)
			mc.UpsertLive(schemas.OpenAI, "k1", false, []string{"live-model"})

			got := mc.GetModelsForProvider(schemas.OpenAI)
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("GetModelsForProvider = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestGetModelsForProvider_PartialListModelsProviderUnionsDatasheet pins the
// fix for Perplexity's partial /v1/models response: a callable-but-unlisted
// datasheet model (the Sonar chat family) must survive once a live entry
// exists, instead of being shadowed by the incomplete live list. The same
// non-deprecated datasheet model stays excluded for a normal provider, whose
// live list is treated as authoritative.
func TestGetModelsForProvider_PartialListModelsProviderUnionsDatasheet(t *testing.T) {
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"sonar": {"provider":"perplexity","mode":"chat","base_model":"sonar"},
		"openai-unlisted": {"provider":"openai","mode":"chat","base_model":"openai-unlisted"}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}
	ds := datasheetForTest(t, nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}

	// Perplexity: live lists only a responses-API model; the unlisted "sonar"
	// chat model must still be unioned in from the datasheet.
	mcPerplexity := catalogWithDatasheetForTest(t, ds)
	mcPerplexity.UpsertLive(schemas.Perplexity, "k1", false, []string{"listed-responses-model"})
	gotPerplexity := mcPerplexity.GetModelsForProvider(schemas.Perplexity)
	slices.Sort(gotPerplexity)
	wantPerplexity := []string{"listed-responses-model", "sonar"}
	if !slices.Equal(gotPerplexity, wantPerplexity) {
		t.Errorf("GetModelsForProvider(Perplexity) = %v, want %v (unlisted datasheet model must be unioned)", gotPerplexity, wantPerplexity)
	}

	// OpenAI is not a partial-list-models provider: its non-deprecated unlisted
	// datasheet model stays shadowed by the authoritative live list.
	mcOpenAI := catalogWithDatasheetForTest(t, ds)
	mcOpenAI.UpsertLive(schemas.OpenAI, "k1", false, []string{"live-model"})
	gotOpenAI := mcOpenAI.GetModelsForProvider(schemas.OpenAI)
	slices.Sort(gotOpenAI)
	wantOpenAI := []string{"live-model"}
	if !slices.Equal(gotOpenAI, wantOpenAI) {
		t.Errorf("GetModelsForProvider(OpenAI) = %v, want %v (non-deprecated unlisted datasheet model must stay shadowed)", gotOpenAI, wantOpenAI)
	}
}

// ptrBool returns a pointer to b, for building schemas.Key fixtures.
// TestGetProvidersForModel_ZeroKeyCustomProviderNotCandidate pins that a
// custom provider that is not keyless and has no keys (its only key was
// rejected at save) does not claim a bare model name. Before the fix it did,
// and the resolver's alphabetical pick routed text-embedding-005 to it ahead
// of vertex, failing with no_key_supports_model.
func TestGetProvidersForModel_ZeroKeyCustomProviderNotCandidate(t *testing.T) {
	const custom schemas.ModelProvider = "harness-oauthkey-run"
	vertexKeys := []schemas.Key{{ID: "v1", Models: schemas.WhiteList{"text-embedding-005"}}}
	for name, seed := range map[string]func(*ModelCatalog){
		"ReplaceKeyConfig": func(mc *ModelCatalog) {
			mc.ReplaceKeyConfig(map[schemas.ModelProvider][]schemas.Key{schemas.Vertex: vertexKeys, custom: nil})
		},
		"SetKeyConfigForProvider": func(mc *ModelCatalog) {
			mc.SetKeyConfigForProvider(schemas.Vertex, vertexKeys)
			mc.SetKeyConfigForProvider(custom, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			mc := catalogForTest(t, nil)
			seed(mc)
			got := mc.GetProvidersForModel("text-embedding-005")
			if !slices.Equal(got, []schemas.ModelProvider{schemas.Vertex}) {
				t.Fatalf("GetProvidersForModel = %v, want [vertex] (zero-key custom provider must not be a candidate)", got)
			}
		})
	}
}

// TestGetProvidersForModel_ZeroKeyKeylessProviderStillCandidate pins the
// other side: a keyless custom provider (is_key_less) with no keys keeps
// claiming any model, since it authenticates without a key.
func TestGetProvidersForModel_ZeroKeyKeylessProviderStillCandidate(t *testing.T) {
	const custom schemas.ModelProvider = "keyless-custom"
	for name, seed := range map[string]func(*ModelCatalog){
		"ReplaceKeyConfig": func(mc *ModelCatalog) {
			mc.ReplaceKeyConfig(map[schemas.ModelProvider][]schemas.Key{custom: nil}, custom)
		},
		"SetKeyConfigForKeylessProvider": func(mc *ModelCatalog) {
			mc.SetKeyConfigForKeylessProvider(custom, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			mc := catalogForTest(t, nil)
			seed(mc)
			if got := mc.GetProvidersForModel("any-model"); !slices.Equal(got, []schemas.ModelProvider{custom}) {
				t.Fatalf("GetProvidersForModel = %v, want [%s]", got, custom)
			}
		})
	}
}

// TestGetProvidersForModel_PatternAliasCandidate pins when a pattern alias makes a provider a candidate for a bare model its upstream does not list.
func TestGetProvidersForModel_PatternAliasCandidate(t *testing.T) {
	pattern := schemas.KeyAliases{"regex:(claude-.*)": {ModelID: "global.anthropic.$1"}}
	all := schemas.WhiteList{"*"}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"pattern":       {{ID: "k1", Models: all, Aliases: pattern}},
		"exact":         {{ID: "k2", Models: all, Aliases: schemas.KeyAliases{"claude-opus-5": {ModelID: "us.anthropic.claude-opus-5"}}}},
		"no-alias":      {{ID: "k3", Models: all}},
		"allow-refuses": {{ID: "k4", Models: schemas.WhiteList{"regex:gpt-.*"}, Aliases: pattern}},
		"blocked":       {{ID: "k5", Models: all, BlacklistedModels: schemas.BlackList{"claude-opus-5"}, Aliases: pattern}},
	}
	mc := catalogForTest(t, nil)
	mc.ReplaceKeyConfig(keys)
	// A listed model keeps a wildcard key from claiming every name, so only the alias can add one.
	for provider, ks := range keys {
		mc.UpsertLive(provider, ks[0].ID, false, []string{"listed-by-" + string(provider)})
		mc.UpsertLive(provider, ks[0].ID, true, []string{"listed-by-" + string(provider)})
	}
	for model, want := range map[string][]schemas.ModelProvider{
		"claude-opus-5":     {"exact", "pattern"},
		"CLAUDE-OPUS-5":     {"exact", "pattern"},
		"claude-sonnet-5":   {"blocked", "pattern"},
		"mistral-large":     nil,
		"regex:(claude-.*)": nil,
	} {
		got := mc.GetProvidersForModel(model)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("GetProvidersForModel(%q) = %v, want %v", model, got, want)
		}
	}
}

func ptrBool(b bool) *bool { return &b }

// TestExtractModelIDs_StripsOwningProviderPrefix verifies the canonical
// shape returned by every provider's ListModels — an ID prefixed with its
// own provider key — gets reduced to a bare model name.
func TestExtractModelIDs_StripsOwningProviderPrefix(t *testing.T) {
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "openai/gpt-4o"},
			{ID: "openai/o1"},
		},
	}
	got, _ := extractModelIDs(resp, schemas.OpenAI)
	slices.Sort(got)
	want := []string{"gpt-4o", "o1"}
	if !slices.Equal(got, want) {
		t.Errorf("extractModelIDs = %v, want %v", got, want)
	}
}

// TestExtractModelIDs_KeepsNestedProviderForGateway covers the
// gateway-provider shape (OpenRouter returns IDs like "openrouter/openai/gpt-4")
// — ParseModelString splits on the first slash, so the parsed prefix matches
// the owning provider and the remainder ("openai/gpt-4") is kept as-is.
func TestExtractModelIDs_KeepsNestedProviderForGateway(t *testing.T) {
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "openrouter/openai/gpt-4"},
			{ID: "openrouter/anthropic/claude-sonnet-4"},
		},
	}
	got, _ := extractModelIDs(resp, schemas.OpenRouter)
	slices.Sort(got)
	want := []string{"anthropic/claude-sonnet-4", "openai/gpt-4"}
	if !slices.Equal(got, want) {
		t.Errorf("extractModelIDs = %v, want %v", got, want)
	}
}

// TestExtractModelIDs_DropsForeignPrefix asserts the defensive filter: an
// ID prefixed with a different provider than the one being upserted is
// excluded. This shouldn't fire in practice (providers self-prefix their
// own list-models output before it reaches here), but the guard exists for
// malformed inputs and the test pins the behavior so refactors don't
// silently invert it.
func TestExtractModelIDs_DropsForeignPrefix(t *testing.T) {
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "openai/gpt-4o"},
			{ID: "anthropic/claude-sonnet"}, // foreign — should be dropped
		},
	}
	got, _ := extractModelIDs(resp, schemas.OpenAI)
	slices.Sort(got)
	want := []string{"gpt-4o"}
	if !slices.Equal(got, want) {
		t.Errorf("extractModelIDs = %v, want %v (anthropic-prefixed entry must be dropped when caller asks for openai)", got, want)
	}
}

// TestExtractModelIDs_NilResp returns nil — the public wrapper relies on
// this to short-circuit cleanly when a list-models call returns no body.
func TestExtractModelIDs_NilResp(t *testing.T) {
	if got, _ := extractModelIDs(nil, schemas.OpenAI); got != nil {
		t.Errorf("extractModelIDs(nil) = %v, want nil", got)
	}
}

// TestExtractModelIDs_Dedup keeps only one entry when the same bare model
// name appears twice in the response (one prefixed, one bare).
func TestExtractModelIDs_Dedup(t *testing.T) {
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "openai/gpt-4o"},
			{ID: "gpt-4o"},
			{ID: "openai/gpt-4o"},
		},
	}
	got, _ := extractModelIDs(resp, schemas.OpenAI)
	if len(got) != 1 || got[0] != "gpt-4o" {
		t.Errorf("extractModelIDs = %v, want [gpt-4o] (deduped)", got)
	}
}

// TestExtractModelIDs_DedupKeepsLatestCreated reads the creation time from
// every row of a duplicated model, not only the first, and keeps the latest.
func TestExtractModelIDs_DedupKeepsLatestCreated(t *testing.T) {
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "openai/gpt-4o"},
			{ID: "gpt-4o", Created: new(int64(100))},
			{ID: "openai/gpt-4o", Created: new(int64(200))},
		},
	}
	got, created := extractModelIDs(resp, schemas.OpenAI)
	if !slices.Equal(got, []string{"gpt-4o"}) {
		t.Errorf("extractModelIDs = %v, want [gpt-4o]", got)
	}
	if want := map[string]int64{"gpt-4o": 200}; !maps.Equal(created, want) {
		t.Errorf("created = %v, want %v", created, want)
	}
}

// TestInvalidateLive_DropsBothFiltersForKey verifies the InvalidateLive
// forwarder reaches the live store and clears filtered + unfiltered entries
// for one (provider, keyID) pair in a single call.
func TestInvalidateLive_DropsBothFiltersForKey(t *testing.T) {
	mc := catalogForTest(t, nil)
	mc.UpsertLive(schemas.OpenAI, "k1", false, []string{"gpt-4o"})
	mc.UpsertLive(schemas.OpenAI, "k1", true, []string{"gpt-4o", "o1"})
	mc.UpsertLive(schemas.OpenAI, "k2", false, []string{"o1"})

	mc.InvalidateLive(schemas.OpenAI, "k1")

	// k1 entries are gone; k2 survives.
	if got := mc.GetModelsForProvider(schemas.OpenAI); !slices.Equal(got, []string{"o1"}) {
		t.Errorf("filtered union after InvalidateLive(k1) = %v, want [o1] (k1 filtered dropped, k2 survives)", got)
	}
	if got := mc.GetUnfilteredModelsForProvider(schemas.OpenAI); len(got) != 0 {
		t.Errorf("unfiltered union after InvalidateLive(k1) = %v, want [] (k1 unfiltered dropped; k2 has no unfiltered entry)", got)
	}
}

// TestInvalidateLiveProvider_DropsAcrossKeys verifies the provider-wide
// forwarder clears every (keyID, mode) combination for the provider.
func TestInvalidateLiveProvider_DropsAcrossKeys(t *testing.T) {
	mc := catalogForTest(t, nil)
	mc.UpsertLive(schemas.OpenAI, "k1", false, []string{"gpt-4o"})
	mc.UpsertLive(schemas.OpenAI, "k2", false, []string{"o1"})
	mc.UpsertLive(schemas.Anthropic, "k1", false, []string{"claude-sonnet"})

	mc.InvalidateLiveProvider(schemas.OpenAI)

	if got := mc.GetModelsForProvider(schemas.OpenAI); len(got) != 0 {
		t.Errorf("OpenAI after InvalidateLiveProvider = %v, want [] (every key dropped)", got)
	}
	// Other providers untouched.
	if got := mc.GetModelsForProvider(schemas.Anthropic); !slices.Equal(got, []string{"claude-sonnet"}) {
		t.Errorf("Anthropic after InvalidateLiveProvider(OpenAI) = %v, want [claude-sonnet]", got)
	}
}

// TestUpsertLiveFromResponseIfCurrent_DropsStaleFetch covers the forwarder for
// the deleted-key race the server hits: a background refresh reads the
// generation, the key is deleted while list-models is in flight (dropping its
// entries), and the response then arrives. No later pass fetches or prunes a
// key that is no longer configured, so committing here would advertise the
// deleted key's models until the process restarted.
func TestUpsertLiveFromResponseIfCurrent_DropsStaleFetch(t *testing.T) {
	mc := catalogForTest(t, nil)
	mc.UpsertLive(schemas.OpenAI, "k1", false, []string{"gpt-4o"})

	gen := mc.LiveGeneration(schemas.OpenAI)
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{{ID: "openai/gpt-4o"}}}

	mc.InvalidateLive(schemas.OpenAI, "k1")

	if mc.UpsertLiveFromResponseIfCurrent(schemas.OpenAI, "k1", false, resp, gen) {
		t.Fatal("committed a list-models response fetched before the key was deleted")
	}
	if got := mc.GetModelsForProvider(schemas.OpenAI); len(got) != 0 {
		t.Errorf("GetModelsForProvider after dropped commit = %v, want [] (deleted key stays gone)", got)
	}
}

// TestUpsertLiveFromResponseIfCurrent_CommitsWhenUnchanged is the happy path:
// the guard must not cost the ordinary refresh anything, so an uncontended
// commit lands the same models UpsertLiveFromResponse would.
func TestUpsertLiveFromResponseIfCurrent_CommitsWhenUnchanged(t *testing.T) {
	mc := catalogForTest(t, nil)
	gen := mc.LiveGeneration(schemas.OpenAI)
	resp := &schemas.BifrostListModelsResponse{
		Data: []schemas.Model{{ID: "openai/gpt-4o"}, {ID: "openai/o1"}},
	}

	if !mc.UpsertLiveFromResponseIfCurrent(schemas.OpenAI, "k1", false, resp, gen) {
		t.Fatal("uncontended guarded commit was dropped")
	}

	got := mc.GetModelsForProvider(schemas.OpenAI)
	slices.Sort(got)
	if want := []string{"gpt-4o", "o1"}; !slices.Equal(got, want) {
		t.Errorf("GetModelsForProvider = %v, want %v", got, want)
	}
}

// TestUpsertLiveFromResponseIfCurrent_NilRespIsNoop keeps the guarded variant
// on the same contract as UpsertLiveFromResponse: a missing response must never
// be able to clear a healthy entry.
func TestUpsertLiveFromResponseIfCurrent_NilRespIsNoop(t *testing.T) {
	mc := catalogForTest(t, nil)
	mc.UpsertLive(schemas.OpenAI, "k1", false, []string{"gpt-4o"})

	if mc.UpsertLiveFromResponseIfCurrent(schemas.OpenAI, "k1", false, nil, mc.LiveGeneration(schemas.OpenAI)) {
		t.Error("nil resp reported as a committed write")
	}
	if got := mc.GetModelsForProvider(schemas.OpenAI); !slices.Equal(got, []string{"gpt-4o"}) {
		t.Errorf("after nil-resp guarded upsert = %v, want [gpt-4o] (entry must survive)", got)
	}
}

// TestGetModelCreatedTimes keeps the provider creation time from cached
// list-models responses, takes the latest time across keys, skips models with
// no time, and drops times when the key is invalidated.
func TestGetModelCreatedTimes(t *testing.T) {
	mc := catalogForTest(t, nil)
	mc.UpsertLiveFromResponse(schemas.OpenAI, "k1", false, &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "openai/model-a", Created: new(int64(100))},
		{ID: "openai/model-b"},
		{ID: "anthropic/other-provider", Created: new(int64(900))},
	}})
	gen := mc.LiveGeneration(schemas.OpenAI)
	if !mc.UpsertLiveFromResponseIfCurrent(schemas.OpenAI, "k2", false, &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "model-a", Created: new(int64(200))},
		{ID: "model-c", Created: new(int64(0))},
	}}, gen) {
		t.Fatal("current generation write was dropped")
	}
	want := map[string]int64{"model-a": 200}
	if got := mc.GetModelCreatedTimes(schemas.OpenAI, false); !maps.Equal(got, want) {
		t.Fatalf("created = %v, want %v", got, want)
	}
	mc.InvalidateLive(schemas.OpenAI, "k2")
	if got := mc.GetModelCreatedTimes(schemas.OpenAI, false); !maps.Equal(got, map[string]int64{"model-a": 100}) {
		t.Fatalf("after invalidation created = %v", got)
	}
	if got := mc.GetModelCreatedTimes(schemas.Anthropic, false); len(got) != 0 {
		t.Fatalf("other providers' rows must not leak: %v", got)
	}
	mc.UpsertLiveFromResponse(schemas.OpenAI, "k1", true, &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "model-hidden", Created: new(int64(500))},
	}})
	if got := mc.GetModelCreatedTimes(schemas.OpenAI, true); !maps.Equal(got, map[string]int64{"model-hidden": 500}) {
		t.Fatalf("unfiltered created = %v, want only the unfiltered entry's times", got)
	}
	if got := mc.GetModelCreatedTimes(schemas.OpenAI, false); !maps.Equal(got, map[string]int64{"model-a": 100}) {
		t.Fatalf("unfiltered times must not leak into filtered reads: %v", got)
	}
}
