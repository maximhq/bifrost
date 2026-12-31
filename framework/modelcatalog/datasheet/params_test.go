package datasheet

import (
	"context"
	"encoding/json"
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
	rows := make(map[string]json.RawMessage)
	for _, model := range []string{
		"gpt-5.5",
		"openrouter/moonshotai/kimi-k2.5",
		"openrouter/openai/gpt-5.5",
		"openrouter/moonshotai/kimi-k2.7",
		"openrouter/moonshotai2/kimi-k2.5",
	} {
		rows[model] = json.RawMessage(`{"mode":"chat"}`)
	}
	s.applyModelParameters(rows)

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

func TestModelListReasoningProviderDeletion(t *testing.T) {
	for _, key := range []string{"shared", "bedrock_mantle/shared"} {
		t.Run(key, func(t *testing.T) {
			s := testStore(t, nil)
			s.applyModelParameters(map[string]json.RawMessage{
				key:     json.RawMessage(`{"provider":"bedrock_mantle","supports_reasoning":true}`),
				"other": json.RawMessage(`{"provider":"openai","mode":"chat"}`),
			})
			s.SetEntryOverrides(context.Background(), []configstoreTables.TableDatasheetOverride{
				{ID: "mantle", Provider: "bedrock_mantle", Model: key, Mode: "chat", ParamsPatch: json.RawMessage(`{"supports_reasoning":null}`)},
			})
			_, present := s.ModelListReasoning(schemas.BedrockMantle, "shared")
			require.False(t, present)
			supported, present := s.ModelListReasoning(schemas.Bedrock, "shared")
			require.True(t, present && supported, "Mantle override must not remove Bedrock's upstream capability")
		})
	}
}

func TestModelListReasoning(t *testing.T) {
	s := testStore(t, map[string]string{"dated": "base"})
	rows := map[string]string{
		"shared":                `{"provider":"bedrock_mantle","supports_reasoning":false}`,
		"other":                 `{"provider":"openai","mode":"chat"}`,
		"openai/other":          `{"provider":"openai","supports_reasoning":true}`,
		"base":                  `{"provider":"openai","supports_reasoning":false}`,
		"openai/dated":          `{"provider":"openai","supports_reasoning":true}`,
		"azure/us/vendor/model": `{"provider":"azure","supports_reasoning":false}`,
		"azure/vendor/model":    `{"provider":"azure","supports_reasoning":true}`,
		"azure/different/model": `{"provider":"azure","supports_reasoning":false}`,
	}
	sheet := make(map[string]json.RawMessage)
	for k, raw := range rows {
		sheet[k] = json.RawMessage(raw)
	}
	s.applyModelParameters(sheet)
	check := func(provider schemas.ModelProvider, model string, supported, present bool) {
		t.Helper()
		got, ok := s.ModelListReasoning(provider, model)
		if got != supported || ok != present {
			t.Errorf("%s/%s: got (%t,%t), want (%t,%t)", provider, model, got, ok, supported, present)
		}
	}
	check(schemas.OpenAI, "other", false, false)
	check(schemas.OpenAI, "dated", false, true)
	check(schemas.Azure, "model", false, true)
	check(schemas.Azure, "vendor/model", true, true)
	check(schemas.OpenAI, "vendor/model", false, false)
	check(schemas.Bedrock, "shared", false, true)
	s.SetEntryOverrides(context.Background(), []configstoreTables.TableDatasheetOverride{
		{ID: "mantle", Provider: "bedrock_mantle", Model: "shared", Mode: "chat", ParamsPatch: json.RawMessage(`{"supports_reasoning":true}`)},
		{ID: "other", Provider: "azure", Model: "other", Mode: "chat", ParamsPatch: json.RawMessage(`{"supports_reasoning":false}`)},
	})
	check(schemas.BedrockMantle, "shared", true, true)
	check(schemas.Bedrock, "shared", false, true)
	check(schemas.Azure, "other", false, true)
	check(schemas.OpenAI, "other", false, false)
	s.SetEntryOverrides(context.Background(), nil)
	check(schemas.BedrockMantle, "shared", false, true)
	check(schemas.Azure, "other", false, false)
	s.applyModelParameters(nil)
	check(schemas.Azure, "vendor/model", true, true)
	s.applyModelParameters(map[string]json.RawMessage{"base": json.RawMessage(`{"provider":"openai","supports_reasoning":true}`)})
	check(schemas.OpenAI, "base-2025-01-01", true, true)
	check(schemas.Azure, "vendor/model", false, false)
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
	s.applyModelParameters(map[string]json.RawMessage{
		"bedrock_mantle/" + model: json.RawMessage(rows["bedrock_mantle/"+model]),
	})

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
	const row = `{"provider":"deepseek","mode":"chat","base_model":"deepseek-v4-flash","server_side_model":"deepseek-flash"}`
	s.configStore = paramsOnlyConfigStore{rows: map[string]string{"deepseek/deepseek-v4-flash": row}}
	s.applyModelParameters(map[string]json.RawMessage{"deepseek/deepseek-v4-flash": json.RawMessage(row)})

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

func TestTextCompletionBackfillFollowsPricingReloads(t *testing.T) {
	s := testStore(t, nil)
	s.applyModelParameters(map[string]json.RawMessage{
		"implicit": json.RawMessage(`{"provider":"openai","max_output_tokens":2048,"supports_reasoning":true}`),
		"explicit": json.RawMessage(`{"provider":"openai","mode":"completion"}`),
	})
	checkImplicit := func(completion bool) {
		t.Helper()
		require.Equal(t, completion, s.IsRequestTypeSupported("implicit", schemas.TextCompletionRequest))
		reasoning, present := s.ModelListReasoning(schemas.OpenAI, "implicit")
		require.True(t, present)
		require.True(t, reasoning)
	}
	checkImplicit(false)
	s.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
		{Model: "implicit", Provider: "openai", Mode: "completion"},
	})
	checkImplicit(true)
	s.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
		{Model: "implicit", Provider: "other", Mode: "completion"},
	})
	checkImplicit(false)
	require.True(t, s.IsRequestTypeSupported("explicit", schemas.TextCompletionRequest))
}
