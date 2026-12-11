package datasheet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// TestModelParameterCandidates checks alias precedence and deterministic suffix matching.
func TestModelParameterCandidates(t *testing.T) {
	s := testStore(t, map[string]string{
		"gpt-4o-2024-08-06": "gpt-4o",
	})
	s.mu.Lock()
	s.modelParameterKeys.store([]string{
		"gpt-5.5",
		"openrouter/moonshotai/kimi-k2.5",
		"openrouter/openai/gpt-5.5",
		"openrouter/moonshotai/kimi-k2.7",
		"openrouter/moonshotai2/kimi-k2.5",
	})
	s.mu.Unlock()

	tests := []struct {
		name  string
		model string
		want  []string
	}{
		{
			name:  "bare model stays first",
			model: "gpt-5.5",
			want:  []string{"gpt-5.5", "openrouter/openai/gpt-5.5"},
		},
		{
			name:  "provider-qualified strips to bare",
			model: "openai/gpt-5.5",
			want:  []string{"openai/gpt-5.5", "gpt-5.5", "openrouter/openai/gpt-5.5"},
		},
		{
			name:  "double-qualified openrouter id strips progressively",
			model: "openrouter/openai/gpt-5.5",
			want:  []string{"openrouter/openai/gpt-5.5", "openai/gpt-5.5", "gpt-5.5"},
		},
		{
			name:  "bare alias finds qualified datasheet keys sorted",
			model: "kimi-k2.5",
			want:  []string{"kimi-k2.5", "openrouter/moonshotai/kimi-k2.5", "openrouter/moonshotai2/kimi-k2.5"},
		},
		{
			name:  "dated model includes canonical base name",
			model: "gpt-4o-2024-08-06",
			want:  []string{"gpt-4o-2024-08-06", "gpt-4o"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := s.modelParameterCandidates(tt.model)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("modelParameterCandidates(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

// A model-parameters sync must invalidate the capability cache, and must keep
// doing so after UpdateSyncConfig runs — operators change the sheet URL or
// interval from the config API at runtime and must not have to restart for
// sheet edits to take effect.
func TestApplyModelParameters_FiresAppliedHook(t *testing.T) {
	usable := map[string]json.RawMessage{
		"gpt-4o": json.RawMessage(`{"supports_reasoning":true}`),
	}

	t.Run("fires on a usable record", func(t *testing.T) {
		s := testStore(t, nil)
		fired := 0
		s.SetOnModelParametersApplied(func() { fired++ })
		if applied := s.applyModelParameters(usable); applied != 1 {
			t.Fatalf("applied = %d, want 1", applied)
		}
		if fired != 1 {
			t.Fatalf("applied hook fired %d times, want 1", fired)
		}
	})

	t.Run("survives a runtime sync-config update", func(t *testing.T) {
		s := testStore(t, nil)
		fired := 0
		s.SetOnModelParametersApplied(func() { fired++ })
		s.UpdateSyncConfig(Config{
			URL:                "file:///pricing.json",
			ModelParametersURL: "file:///params.json",
			SyncInterval:       time.Hour,
		})
		if applied := s.applyModelParameters(usable); applied != 1 {
			t.Fatalf("applied = %d, want 1", applied)
		}
		if fired != 1 {
			t.Fatalf("applied hook fired %d times after UpdateSyncConfig, want 1", fired)
		}
	})

	// A feed with nothing usable must leave the derived indexes alone too, or
	// the deployment is split: an empty parameter allowlist alongside capability
	// records that still describe the previous sheet.
	t.Run("leaves the derived indexes untouched on an empty feed", func(t *testing.T) {
		s := testStore(t, nil)
		if applied := s.applyModelParameters(usable); applied != 1 {
			t.Fatalf("seed applied = %d, want 1", applied)
		}
		s.mu.RLock()
		seeded := s.supportedParams.Len()
		s.mu.RUnlock()

		if applied := s.applyModelParameters(map[string]json.RawMessage{
			"a": json.RawMessage(`{}`),
		}); applied != 0 {
			t.Fatalf("applied = %d, want 0", applied)
		}
		s.mu.RLock()
		after := s.supportedParams.Len()
		s.mu.RUnlock()
		if after != seeded {
			t.Errorf("supportedParams size = %d after an empty feed, want %d (unchanged)", after, seeded)
		}
	})

	// The flush is what refills the cache, so a feed carrying nothing usable
	// must not drop records it cannot replace.
	t.Run("does not fire when every record is empty", func(t *testing.T) {
		s := testStore(t, nil)
		fired := 0
		s.SetOnModelParametersApplied(func() { fired++ })
		applied := s.applyModelParameters(map[string]json.RawMessage{
			"a": json.RawMessage(`{}`),
			"b": json.RawMessage(`{"provider":"openai"}`),
		})
		if applied != 0 {
			t.Fatalf("applied = %d, want 0 for empty records", applied)
		}
		if fired != 0 {
			t.Fatalf("applied hook fired %d times on an empty feed, want 0", fired)
		}
	})
}

// paramsOnlyConfigStore answers model-parameter reads and nothing else. The
// embedded interface is nil, so any other call panics rather than passing.
type paramsOnlyConfigStore struct {
	configstore.ConfigStore
	rows map[string]string // model key -> raw JSON
}

func (s paramsOnlyConfigStore) GetModelParametersByModel(_ context.Context, model string) (*configstoreTables.TableModelParameters, error) {
	data, ok := s.rows[model]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	return &configstoreTables.TableModelParameters{Model: model, Data: data}, nil
}

// normalizeProvider folds every "*bedrock*" row provider onto "bedrock", so a
// bedrock_mantle lookup matched nothing and every capability check on that
// provider silently fell back — routing /v1/responses natively for models the
// sheet only lists on /v1/chat/completions.
func TestLoadModelCapabilities_MatchesBedrockMantleRows(t *testing.T) {
	const model = "openai.gpt-oss-safeguard-20b"
	rows := map[string]string{
		model:                     `{"provider":"bedrock","mode":"chat"}`,
		"bedrock_mantle/" + model: `{"provider":"bedrock_mantle","mode":"chat","supported_endpoints":["/v1/chat/completions"]}`,
	}
	s := testStore(t, nil)
	s.configStore = paramsOnlyConfigStore{rows: rows}
	s.modelParameterKeys.store([]string{"bedrock_mantle/" + model})

	caps, err := s.LoadModelCapabilities(context.Background(), schemas.BedrockMantle, model)
	if err != nil {
		t.Fatalf("LoadModelCapabilities: %v", err)
	}
	if caps == nil {
		t.Fatal("no capabilities for a bedrock_mantle model the sheet has a row for")
	}
	if !slices.Equal(caps.SupportedEndpoints, []string{"/v1/chat/completions"}) {
		t.Fatalf("SupportedEndpoints = %v, want the bedrock_mantle row's", caps.SupportedEndpoints)
	}
	schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities { return caps })
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	if schemas.ResolveModelCaps(schemas.BedrockMantle, model).SupportsResponsesEndpoint(true) {
		t.Error("responses reported as supported for a chat-completions-only model")
	}

	// The plain bedrock row still resolves for a bedrock lookup.
	bedrockCaps, err := s.LoadModelCapabilities(context.Background(), schemas.Bedrock, model)
	if err != nil {
		t.Fatalf("LoadModelCapabilities(bedrock): %v", err)
	}
	if bedrockCaps == nil || len(bedrockCaps.SupportedEndpoints) != 0 {
		t.Errorf("bedrock lookup resolved to %+v, want the plain bedrock row", bedrockCaps)
	}
}

// server_side_model rides the model-parameters row (no pricing column, no
// migration), so it must survive the row -> capability record decode for the
// provider's runtime lookup.
func TestLoadModelCapabilities_CarriesServerSideModel(t *testing.T) {
	s := testStore(t, nil)
	s.configStore = paramsOnlyConfigStore{rows: map[string]string{
		"deepseek/deepseek-v4-flash": `{"provider":"deepseek","mode":"chat","base_model":"deepseek-v4-flash","server_side_model":"deepseek-flash"}`,
	}}
	s.modelParameterKeys.store([]string{"deepseek/deepseek-v4-flash"})

	caps, err := s.LoadModelCapabilities(context.Background(), schemas.DeepSeek, "deepseek-v4-flash")
	if err != nil {
		t.Fatalf("LoadModelCapabilities: %v", err)
	}
	if caps == nil || caps.ServerSideModel == nil || *caps.ServerSideModel != "deepseek-flash" {
		t.Fatalf("ServerSideModel = %+v, want deepseek-flash", caps)
	}
}

// A URL sync must retain provider-qualified rows that exist only in the DB.
func TestSyncModelParamsFromURL_PreservesDBOnlyRows(t *testing.T) {
	ctx := t.Context()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(context.Background()) })

	const model = "custom-params-model"
	const customKey = "custom-anthropic/" + model
	const customData = `{"provider":"custom-anthropic","max_output_tokens":32000}`
	const emptyKey = "custom-anthropic/empty-feed-model"
	const dbOnlyKey = "custom-anthropic/db-only-model"
	if err := cs.UpsertModelParametersBatch(ctx, []configstoreTables.TableModelParameters{
		{Model: customKey, Data: customData},
		{Model: emptyKey, Data: customData},
		{Model: dbOnlyKey, Data: customData},
	}); err != nil {
		t.Fatal(err)
	}

	feedPath := filepath.Join(t.TempDir(), "params.json")
	if err := os.WriteFile(feedPath, []byte(`{
		"custom-params-model":{"provider":"anthropic","max_output_tokens":16000},
		"custom-anthropic/custom-params-model":{"max_output_tokens":"invalid"},
		"custom-anthropic/empty-feed-model":{"supported_endpoints":[]}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newForTest(t, cs, nil, Config{ModelParametersURL: "file://" + feedPath})
	if _, err := s.LoadModelParamsFromDB(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncModelParamsFromURL(ctx); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{model, "empty-feed-model", "db-only-model"} {
		caps, err := s.LoadModelCapabilities(ctx, "custom-anthropic", name)
		if err != nil || caps == nil || caps.MaxOutputTokens == nil || *caps.MaxOutputTokens != 32000 {
			t.Fatalf("stored capabilities for %s after sync = %+v, err = %v; want max_output_tokens 32000", name, caps, err)
		}
	}
	row, err := cs.GetModelParametersByModel(ctx, customKey)
	if err != nil || row == nil || row.Data != customData {
		t.Fatalf("DB-only row after sync = %+v, err = %v", row, err)
	}
	emptyRow, err := cs.GetModelParametersByModel(ctx, emptyKey)
	if err != nil || emptyRow == nil || emptyRow.Data != customData {
		t.Fatalf("row shadowed by empty feed data = %+v, err = %v", emptyRow, err)
	}
}

// TestSyncModelParamsFromURL_ProviderCollisions checks both persistence and lookup
// after sync and reload, including legitimate updates beside rejected records.
func TestSyncModelParamsFromURL_ProviderCollisions(t *testing.T) {
	ctx := t.Context()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(context.Background()) })

	const stored = `{"provider":"custom-anthropic","max_output_tokens":32000,"supported_endpoints":["/v1/chat/completions"]}`
	const providerless = `{"max_output_tokens":16000,"supported_endpoints":["/v1/responses"]}`
	const explicitValues = `{"provider":"custom-anthropic","max_output_tokens":0,"supports_reasoning":false,"synthetic_structured_output_tool_prefix":"","supported_endpoints":["/v1/responses"]}`
	const replacement = `{"provider":"other-provider","max_output_tokens":16000,"supported_endpoints":["/v1/responses"]}`
	for i, tc := range []struct {
		name, existing, incoming, want string
	}{
		{"missing provider", stored, providerless, stored},
		{"missing provider with explicit zero", stored, `{"max_output_tokens":0}`, stored},
		{"empty provider", stored, `{"provider":"","max_output_tokens":0}`, stored},
		{"null provider", stored, `{"provider":null,"max_output_tokens":0}`, stored},
		{"blank provider", stored, `{"provider":" \t","max_output_tokens":0}`, stored},
		{"numeric provider", stored, `{"provider":123,"max_output_tokens":0}`, stored},
		{"boolean provider", stored, `{"provider":false,"max_output_tokens":0}`, stored},
		{"array provider", stored, `{"provider":["custom-anthropic"],"max_output_tokens":0}`, stored},
		{"object provider", stored, `{"provider":{"name":"custom-anthropic"},"max_output_tokens":0}`, stored},
		{"null record", stored, `null`, stored},
		{"malformed capability", stored, `{"provider":"custom-anthropic","max_output_tokens":"bad"}`, stored},
		{"empty nested capabilities", stored, `{"provider":"custom-anthropic","reasoning_budget":{},"model_parameters":[{}]}`, stored},
		{"declared empty parameters", stored, `{"provider":"custom-anthropic","model_parameters":[]}`, `{"provider":"custom-anthropic","model_parameters":[]}`},
		{"new declared empty parameters", "", `{"provider":"custom-anthropic","model_parameters":[]}`, `{"provider":"custom-anthropic","model_parameters":[]}`},
		{"providerless empty parameters collision", stored, `{"model_parameters":[]}`, stored},
		{"new providerless empty parameters", "", `{"model_parameters":[]}`, `{"model_parameters":[]}`},
		{"null parameters", stored, `{"provider":"custom-anthropic","model_parameters":null}`, stored},
		{"absent parameters", stored, `{"provider":"custom-anthropic"}`, stored},
		{"explicit values with provider", stored, explicitValues, explicitValues},
		{"explicit provider change", stored, replacement, replacement},
		{"new providerless record", "", providerless, providerless},
		{"providerless update", `{"max_output_tokens":32000}`, providerless, providerless},
		{"provider added", providerless, stored, stored},
		{"new provider record", "", stored, stored},
		{"empty stored provider", `{"provider":"","max_output_tokens":32000}`, providerless, providerless},
		{"null stored provider", `{"provider":null,"max_output_tokens":32000}`, providerless, providerless},
		{"blank stored provider", `{"provider":" ","max_output_tokens":32000}`, providerless, providerless},
		{"malformed stored provider", `{"provider":123,"max_output_tokens":32000}`, providerless, providerless},
	} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixed=%t", tc.name, mixed), func(t *testing.T) {
				model := fmt.Sprintf("collision-model-%d-%t", i, mixed)
				key := "custom-anthropic/" + model
				if tc.existing != "" {
					require.NoError(t, cs.UpsertModelParametersBatch(ctx, []configstoreTables.TableModelParameters{{Model: key, Data: tc.existing}}))
				}
				path := filepath.Join(t.TempDir(), "params.json")
				// A healthy sibling must still be applied when the colliding row is rejected.
				siblingKey := "healthy-" + model
				feed := fmt.Sprintf(`{%q:%s}`, key, tc.incoming)
				if mixed {
					feed = fmt.Sprintf(`{%q:%s,%q:%s}`, key, tc.incoming, siblingKey, providerless)
				}
				require.NoError(t, os.WriteFile(path, []byte(feed), 0o600))
				s := newForTest(t, cs, nil, Config{ModelParametersURL: "file://" + path})
				_, err := s.LoadModelParamsFromDB(ctx)
				require.NoError(t, err)
				require.NoError(t, s.SyncModelParamsFromURL(ctx))
				row, err := cs.GetModelParametersByModel(ctx, key)
				require.NoError(t, err)
				require.JSONEq(t, tc.want, row.Data)
				if mixed {
					sibling, err := cs.GetModelParametersByModel(ctx, siblingKey)
					require.NoError(t, err)
					require.JSONEq(t, providerless, sibling.Data)
				}

				var want struct {
					Provider string
					schemas.ModelCapabilities
				}
				require.NoError(t, json.Unmarshal([]byte(tc.want), &want))
				for _, reload := range []bool{false, true} {
					if reload {
						s = newForTest(t, cs, nil, Config{})
						_, err := s.LoadModelParamsFromDB(ctx)
						require.NoError(t, err)
					}
					caps, err := s.LoadModelCapabilities(ctx, schemas.ModelProvider(want.Provider), model)
					require.NoError(t, err)
					if want.Provider == "" {
						require.Nil(t, caps)
					} else {
						require.Equal(t, &want.ModelCapabilities, caps)
					}
					require.Equal(t, slices.Contains(want.SupportedEndpoints, "/v1/chat/completions"), s.IsRequestTypeSupported(key, schemas.ChatCompletionRequest))
					require.Equal(t, slices.Contains(want.SupportedEndpoints, "/v1/responses"), s.IsRequestTypeSupported(key, schemas.ResponsesRequest))
					if want.ModelParameters == nil {
						require.Contains(t, s.GetSupportedParameters(key), "max_tokens")
					} else {
						require.Empty(t, want.ModelParameters)
						for _, param := range []string{"temperature", "top_p", "stop", "max_tokens", "max_completion_tokens", "max_output_tokens"} {
							require.NotContains(t, s.GetSupportedParameters(key), param, "explicit empty list must clear the previous sampling/token allowlist")
						}
					}
				}
			})
		}
	}
}

// Model identity must survive an empty derived parameter allowlist. In
// particular, a bare model name must still find a provider-qualified DB row.
func TestModelParameters_EmptySupportedParams(t *testing.T) {
	ctx := t.Context()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(context.Background()) })

	rows := []configstoreTables.TableModelParameters{
		{Model: "custom-anthropic/empty-params", Data: `{"provider":"custom-anthropic","max_output_tokens":32000,"model_parameters":[]`},
		{Model: "openrouter/vendor/ignored-params", Data: `{"provider":"openrouter","max_output_tokens":16000,"supported_endpoints":["/v1/chat/completions"],"model_parameters":[{"id":"stream"},{"id":"promptTools"},{"id":"image_detail"}]`},
		{Model: "bedrock_mantle/false-flags", Data: `{"provider":"bedrock_mantle","model_parameters":[]`},
	}
	for i := range rows {
		rows[i].Data += `,"supports_reasoning_with_tool_calls":false,"supports_reasoning_summary_detailed":false,"supports_reasoning_summary_concise":false,"supports_reasoning_summary_auto":false}`
	}
	require.NoError(t, cs.UpsertModelParametersBatch(ctx, rows))
	feedPath := filepath.Join(t.TempDir(), "params.json")
	require.NoError(t, os.WriteFile(feedPath, []byte(`{}`), 0o600))
	cfg := Config{ModelParametersURL: "file://" + feedPath}
	s := newForTest(t, cs, nil, cfg)
	loaded, err := s.LoadModelParamsFromDB(ctx)
	require.NoError(t, err)
	require.Equal(t, len(rows), loaded)

	check := func(t *testing.T) {
		t.Helper()
		for _, row := range rows {
			t.Run(row.Model, func(t *testing.T) {
				var want schemas.ModelCapabilities
				require.NoError(t, json.Unmarshal([]byte(row.Data), &want))
				require.Nil(t, s.GetSupportedParameters(row.Model), "retain compat's existing no-allowlist behavior")
				provider, model, _ := strings.Cut(row.Model, "/")
				aliases := []string{row.Model, model}
				if _, bare, nested := strings.Cut(model, "/"); nested {
					aliases = append(aliases, bare)
				}
				for _, alias := range aliases {
					t.Run(alias, func(t *testing.T) {
						caps, err := s.LoadModelCapabilities(ctx, schemas.ModelProvider(provider), alias)
						require.NoError(t, err)
						require.NotNil(t, caps, "existing model must resolve despite an empty parameter allowlist")
						require.Equal(t, &want, caps)
						resolved, err := s.ResolveModelParameters(ctx, alias)
						require.NoError(t, err)
						require.Equal(t, row.Model, resolved.Model)
						require.JSONEq(t, row.Data, resolved.Data)
						other, err := s.LoadModelCapabilities(ctx, schemas.OpenAI, alias)
						require.NoError(t, err)
						require.Nil(t, other, "must not return another provider's capabilities")
					})
				}
			})
		}
		unknown, err := s.LoadModelCapabilities(ctx, schemas.OpenAI, "unknown-model")
		require.NoError(t, err)
		require.Nil(t, unknown)
	}
	t.Run("DB load", check)
	require.NoError(t, s.SyncModelParamsFromURL(ctx))
	t.Run("empty feed preserves snapshot", check)
	require.NoError(t, os.WriteFile(feedPath, []byte(`{"unrelated":{"provider":"openai","max_output_tokens":1000}}`), 0o600))
	require.NoError(t, s.SyncModelParamsFromURL(ctx))
	t.Run("sync preserves DB-only rows", check)
	s = newForTest(t, cs, nil, cfg)
	loaded, err = s.LoadModelParamsFromDB(ctx)
	require.NoError(t, err)
	require.Equal(t, len(rows)+1, loaded)
	t.Run("restart", check)
}

// BenchmarkModelParameterCandidates measures alias lookup across a 1002-row snapshot.
func BenchmarkModelParameterCandidates(b *testing.B) {
	rows := make(map[string]json.RawMessage, 1002)
	for i := range 1000 {
		rows[fmt.Sprintf("provider/model-%d", i)] = json.RawMessage(`{"max_output_tokens":32000}`)
	}
	rows["openai/target"] = json.RawMessage(`{"max_output_tokens":32000}`)
	rows["openrouter/openai/target"] = json.RawMessage(`{"max_output_tokens":32000}`)
	s := testStore(b, nil)
	s.applyModelParameters(rows)
	for _, model := range []string{"target", "openai/target", "openrouter/openai/target", "missing"} {
		b.Run(model, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s.modelParameterCandidates(model)
			}
		})
	}
}

// The text_completion backfill checks pricingData for a completion-mode row,
// which must match when the pricing row is spelled in another casing.
func TestApplyModelParameters_TextCompletionBackfillMatchesAnyCase(t *testing.T) {
	s := testStore(t, nil)
	s.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
		{Model: "GPT-3.5-Turbo-Instruct", Provider: "openai", Mode: "completion"},
	})
	s.applyModelParameters(map[string]json.RawMessage{
		"gpt-3.5-turbo-instruct": json.RawMessage(`{"provider":"openai","mode":"chat"}`),
	})
	if !s.IsRequestTypeSupported("gpt-3.5-turbo-instruct", schemas.TextCompletionRequest) {
		t.Fatal("expected text_completion to be backfilled from the GPT-3.5-Turbo-Instruct pricing row")
	}
}

// The presence a capability lookup answers from reports a provider exactly when a
// row can answer for it: a provider with no row and no patch is absent, so the
// catalog skips a lookup that could only return nothing.
func TestHasCapabilityRows(t *testing.T) {
	s := newTestStore(t)
	if s.HasCapabilityRows("acme") {
		t.Fatal("a store with no params sheet reports a provider present")
	}

	s.applyModelParameters(map[string]json.RawMessage{
		"acme/own": json.RawMessage(`{"provider":"acme","max_output_tokens":4096}`),
	})
	if !s.HasCapabilityRows("acme") {
		t.Fatal("a provider with a usable sheet row is reported absent")
	}
	if s.HasCapabilityRows("other-acme") {
		t.Errorf("another provider must not answer from acme's row")
	}

	// An unusable row contributes nothing to any index, and nothing to presence
	// either: LoadModelCapabilities rejects it.
	s2 := newTestStore(t)
	s2.applyModelParameters(map[string]json.RawMessage{
		"acme/own":        json.RawMessage(`{"provider":"acme"}`),
		"acme/malformed":  json.RawMessage(`{"provider":"acme","max_output_tokens":"big"}`),
		"acme/empty-list": json.RawMessage(`{}`),
	})
	if s2.HasCapabilityRows("acme") {
		t.Error("a provider whose every row is unusable is reported present")
	}
}

// A sheet row naming no provider is not a wildcard: the loader skips it, because a
// row only answers for the provider it names, so it must not report any provider
// present. Presence is what lets core skip an own lookup, and a wildcard here would
// turn the skip off for every provider on the strength of a row none of them can be
// served from. This pins the providerless-row shape's presence directly; the
// loader's nil answer for the same row is pinned by
// TestHasCapabilityRows_ProviderlessSheetRowHidesNothing.
func TestHasCapabilityRows_ProviderlessRowIsNotAWildcard(t *testing.T) {
	s := newTestStore(t)
	s.applyModelParameters(map[string]json.RawMessage{
		"gpt-shared": json.RawMessage(`{"max_output_tokens":4096}`),
	})
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, "some-custom"} {
		if s.HasCapabilityRows(provider) {
			t.Errorf("%s reported present although the sheet's only row names no provider", provider)
		}
	}

	// A provider-named row beside it is present, so the absence above is the
	// providerless row's doing and not an empty-presence artefact.
	s.applyModelParameters(map[string]json.RawMessage{
		"gpt-shared":   json.RawMessage(`{"max_output_tokens":4096}`),
		"acme/only-me": json.RawMessage(`{"provider":"acme","max_output_tokens":4096}`),
	})
	if !s.HasCapabilityRows("acme") {
		t.Error("a row naming a provider must report it present")
	}
	if s.HasCapabilityRows("some-custom") {
		t.Error("a provider named by no row must stay absent")
	}
}

// LoadModelCapabilities folds a row's provider with normalizeProvider, so presence
// must report a folded spelling too: a bedrock_mantle row answers for both.
func TestHasCapabilityRows_FoldsLikeTheLookup(t *testing.T) {
	s := newTestStore(t)
	s.applyModelParameters(map[string]json.RawMessage{
		"bedrock_mantle/some-model": json.RawMessage(`{"provider":"bedrock_mantle","mode":"chat"}`),
	})
	for _, provider := range []schemas.ModelProvider{schemas.BedrockMantle, schemas.Bedrock} {
		if !s.HasCapabilityRows(provider) {
			t.Errorf("%s reported absent for a bedrock_mantle row the lookup matches", provider)
		}
	}
	// The lookup compares the row's provider exactly and folded, never lowercased
	// alone, so a spelling it cannot match must not be reported present either.
	if s.HasCapabilityRows("bedrock-Mantle") {
		t.Error("a spelling the lookup cannot match was reported present")
	}
}

// A params override can describe a model the sheet does not list, so a patch makes
// its provider present on its own and drops it again when removed.
func TestHasCapabilityRows_FollowsParamsOverrides(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	s.applyModelParameters(map[string]json.RawMessage{
		"sheet-model": json.RawMessage(`{"provider":"openai","mode":"chat"}`),
	})
	custom := configstoreTables.TableDatasheetOverride{
		ID: "custom", Provider: "acme", Model: "patched-model", Mode: "chat", IsCustom: true,
		ParamsPatch: json.RawMessage(`{"mode": "chat", "supports_function_calling": true}`),
	}
	if s.HasCapabilityRows("acme") {
		t.Fatal("acme reported present with no sheet row and no patch")
	}

	s.SetEntryOverrides(ctx, []configstoreTables.TableDatasheetOverride{custom})
	if !s.HasCapabilityRows("acme") {
		t.Fatal("a provider with a params override is reported absent")
	}
	if !s.HasCapabilityRows("ACME") {
		t.Error("the patch's provider spelling must match regardless of case")
	}

	s.DeleteEntryOverride(ctx, custom.ID)
	if s.HasCapabilityRows("acme") {
		t.Fatal("a removed params override still reports its provider present")
	}
	if !s.HasCapabilityRows(schemas.OpenAI) {
		t.Error("the sheet's own provider must survive an override removal")
	}
}

// Presence is structural, not a record of load success: a row whose provider it
// names keeps the provider present even when a load for one of its models fails,
// so the next request retries the lookup instead of being short-circuited to
// "no capabilities". A presence rebuilt from load results would instead forget the
// provider on the first blip and skip every row it holds until the next apply.
func TestHasCapabilityRows_SurvivesAFailedLoad(t *testing.T) {
	const (
		model  = "flaky-model"
		rowDDL = `{"provider":"acme","mode":"chat","max_output_tokens":4096}`
	)
	ctx := context.Background()
	s := testStore(t, nil)
	store := &transientStore{rows: map[string]string{model: rowDDL}}
	s.configStore = store
	// The row is in the sheet, which is what presence records — it says nothing
	// about whether a read of that row will succeed.
	s.applyModelParameters(map[string]json.RawMessage{model: json.RawMessage(rowDDL)})
	if !s.HasCapabilityRows("acme") {
		t.Fatal("a provider with a sheet row must be present before any load")
	}

	// The store is briefly unreachable. ErrNotFound would only mean "no row", so
	// the outage is a different error, the one that makes the loader report it.
	store.failErr = errors.New("store unavailable")
	caps, err := s.LoadModelCapabilities(ctx, "acme", model)
	if err == nil {
		t.Fatalf("expected the failed load to report an error, got caps=%+v", caps)
	}
	if !errors.Is(err, store.failErr) {
		t.Fatalf("expected the store's error to be reported, got %v", err)
	}
	if !s.HasCapabilityRows("acme") {
		t.Fatal("a failed load must not clear presence; the next request has to retry")
	}

	// The store recovers: the retry that presence kept possible now answers.
	store.failErr = nil
	caps, err = s.LoadModelCapabilities(ctx, "acme", model)
	if err != nil {
		t.Fatalf("the retry after the outage failed: %v", err)
	}
	if caps == nil || caps.MaxOutputTokens == nil || *caps.MaxOutputTokens != 4096 {
		t.Fatalf("the retry must answer the row, got %+v", caps)
	}
	if !s.HasCapabilityRows("acme") {
		t.Fatal("presence must still report the provider after a successful retry")
	}
}

// transientStore behaves like paramsOnlyConfigStore but can fail one read with an
// error that is not ErrNotFound, the shape of a momentary store outage. The zero
// failure is none; the pointer is written by the test between attempts.
type transientStore struct {
	configstore.ConfigStore // nil: any other call panics rather than passing
	rows                    map[string]string
	failErr                 error
}

func (s *transientStore) GetModelParametersByModel(_ context.Context, model string) (*configstoreTables.TableModelParameters, error) {
	if s.failErr != nil {
		return nil, s.failErr
	}
	data, ok := s.rows[model]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	return &configstoreTables.TableModelParameters{Model: model, Data: data}, nil
}

// A sheet row naming no provider is not reachable: LoadModelCapabilities skips it
// because a row only answers when its own provider matches. Presence must not turn
// such a row into a wildcard, or every unrelated provider would report present and
// lose the own-lookup skip for a row it can never be served from.
func TestHasCapabilityRows_ProviderlessSheetRowHidesNothing(t *testing.T) {
	const (
		model = "no-provider-model"
		row   = `{"mode":"chat","max_output_tokens":2048}`
	)
	ctx := context.Background()
	s := newTestStore(t)
	s.applyModelParameters(map[string]json.RawMessage{model: json.RawMessage(row)})

	// The row cannot serve any provider, which is what makes a narrowed presence
	// safe here.
	for _, provider := range []schemas.ModelProvider{"rowless-custom", "unrelated"} {
		caps, err := s.LoadModelCapabilities(ctx, provider, model)
		if err != nil {
			t.Fatalf("LoadModelCapabilities(%s): %v", provider, err)
		}
		if caps != nil {
			t.Fatalf("%s: a row naming no provider must not answer, got %+v", provider, caps)
		}
		if s.HasCapabilityRows(provider) {
			t.Errorf("%s reported present although no row can answer for it", provider)
		}
	}
}

// Presence is published as one set: after a sheet apply and a patch install, the
// same answer holds for both sources, and a provider that moves from the patches
// into the sheet across a reload stays present either way.
func TestHasCapabilityRows_ServesSheetAndPatchSources(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	s.applyModelParameters(map[string]json.RawMessage{
		"sheet-model": json.RawMessage(`{"provider":"openai","mode":"chat","max_output_tokens":4096}`),
	})
	s.SetEntryOverrides(ctx, []configstoreTables.TableDatasheetOverride{{
		ID: "acme", Provider: "acme", Model: "acme-model", Mode: "chat", IsCustom: true,
		ParamsPatch: json.RawMessage(`{"mode": "chat"}`),
	}})
	if !s.HasCapabilityRows(schemas.OpenAI) {
		t.Fatal("the sheet's provider must be present in the unified set")
	}
	if !s.HasCapabilityRows("acme") || !s.HasCapabilityRows("ACME") {
		t.Fatal("a patch's provider must be present in the unified set, whatever its case")
	}
	if s.HasCapabilityRows("untouched") {
		t.Fatal("a provider neither source names must be absent")
	}

	// acme leaves the patches and lands in the sheet, the move a reload performs.
	s.SetEntryOverrides(ctx, nil)
	s.applyModelParameters(map[string]json.RawMessage{
		"sheet-model": json.RawMessage(`{"provider":"openai","mode":"chat","max_output_tokens":4096}`),
		"acme/own":    json.RawMessage(`{"provider":"acme","mode":"chat"}`),
	})
	if !s.HasCapabilityRows("acme") {
		t.Fatal("a provider that moved from the patches into the sheet is reported absent")
	}
}

// A provider that moves between the two presence sources must never be reported
// absent once both name it: the rebuild holds both source locks together, so a
// sync publishing the sheet row and an override delete removing the patch cannot
// be observed as a gap. Run under -race: the writers and the reader race by
// design, and only the paired locks make the answer consistent.
func TestHasCapabilityRows_ConcurrentSheetAndPatchMove(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	const sheetModel = "acme/own"
	acmeRow := json.RawMessage(`{"provider":"acme","mode":"chat"}`)
	// A usable row for another provider: the feed that removes acme from the sheet
	// still applies, so the rebuild runs with acme gone. An empty feed would be kept
	// as-is (the empty-feed guard) and never clear the sheet.
	otherFeed := map[string]json.RawMessage{
		"other/model": json.RawMessage(`{"provider":"other","mode":"chat"}`),
	}
	acmeOnly := map[string]json.RawMessage{sheetModel: acmeRow}
	patch := []configstoreTables.TableDatasheetOverride{{
		ID: "acme", Provider: "acme", Model: sheetModel, Mode: "chat", IsCustom: true,
		ParamsPatch: json.RawMessage(`{"mode": "chat"}`),
	}}
	// Both sources name acme before anything runs.
	s.SetEntryOverrides(ctx, patch)
	s.applyModelParameters(acmeOnly)
	if !s.HasCapabilityRows("acme") {
		t.Fatal("acme must start present from both sources")
	}

	// INVARIANT: at least one source names acme at every step below, so a false
	// answer is a torn read between the two presence sources, which the paired
	// locks prevent — never a genuine absence.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if !s.HasCapabilityRows("acme") {
				t.Error("acme was reported absent while at least one source named it")
				return
			}
		}
	}()

	for range 200 {
		// Patch toggles off and on while the sheet keeps naming acme...
		s.SetEntryOverrides(ctx, nil)
		s.SetEntryOverrides(ctx, patch)
		// ...then the sheet drops and returns acme while the patch keeps naming it.
		s.applyModelParameters(otherFeed)
		s.applyModelParameters(acmeOnly)
	}
	close(stop)
	<-done
}

// The rebuild must hold both source locks for the whole read, so no writer can slip
// between them and the published set is one point in time. Pinned structurally: while
// the caller holds entryOverridesMu, a rebuild that had released the sheet lock before
// reading the patches would let a sheet write through — exactly the tear the paired
// read prevents.
func TestRebuildCapabilityPresenceHoldsBothSourceLocks(t *testing.T) {
	s := newTestStore(t)
	s.applyModelParameters(map[string]json.RawMessage{
		"acme/own": json.RawMessage(`{"provider":"acme","mode":"chat"}`),
	})

	s.entryOverridesMu.Lock()
	rebuilt := make(chan struct{})
	go func() {
		defer close(rebuilt)
		s.rebuildCapabilityPresence()
	}()
	// Poll until the rebuild holds the sheet read lock. Until then TryLock succeeds and
	// is released again; once mu.TryLock fails the rebuild holds mu.RLock and is blocked
	// on the patch lock we hold here, so the observation stays true until we release it.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if !s.mu.TryLock() {
			break
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			s.entryOverridesMu.Unlock()
			<-rebuilt
			t.Fatal("the rebuild never took the sheet lock")
		}
		time.Sleep(time.Millisecond)
	}
	s.entryOverridesMu.Unlock()
	<-rebuilt
	if !s.HasCapabilityRows("acme") {
		t.Fatal("the rebuild must still publish the sheet's provider")
	}
}
