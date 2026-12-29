package bedrock

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func modelIDs(models []schemas.Model) []string {
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	return ids
}

func testListPipeline(allowed schemas.WhiteList, blacklisted schemas.BlackList) *providerUtils.ListModelsPipeline {
	return &providerUtils.ListModelsPipeline{
		AllowedModels:     allowed,
		BlacklistedModels: blacklisted,
		ProviderKey:       schemas.Bedrock,
		MatchFns:          providerUtils.DefaultMatchFns(),
	}
}

func TestInferenceProfilesToBifrostListModelsResponse(t *testing.T) {
	foundation := map[string]*BedrockModel{
		"anthropic.claude-sonnet-4-6": {
			ModelID:          "anthropic.claude-sonnet-4-6",
			ProviderName:     "Anthropic",
			InputModalities:  []string{"TEXT", "IMAGE"},
			OutputModalities: []string{"TEXT"},
		},
	}
	profiles := &BedrockListInferenceProfilesResponse{
		InferenceProfileSummaries: []BedrockInferenceProfileSummary{
			{
				InferenceProfileID:   "us.anthropic.claude-sonnet-4-6",
				InferenceProfileName: "US Anthropic Claude Sonnet 4.6",
				Status:               "ACTIVE",
				Models: []BedrockInferenceProfileModel{
					{ModelArn: "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-sonnet-4-6"},
					{ModelArn: "arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-sonnet-4-6"},
				},
			},
			{
				InferenceProfileID:   "global.anthropic.claude-sonnet-4-6",
				InferenceProfileName: "Global Anthropic Claude Sonnet 4.6",
				Status:               "ACTIVE",
				Models:               []BedrockInferenceProfileModel{{ModelArn: "arn:aws:bedrock:::foundation-model/anthropic.claude-sonnet-4-6"}},
			},
			{
				InferenceProfileID:   "us.meta.llama3-2-1b-instruct-v1:0",
				InferenceProfileName: "US Meta Llama 3.2 1B Instruct",
				Status:               "ACTIVE",
				Models:               []BedrockInferenceProfileModel{{ModelArn: "arn:aws:bedrock:us-east-1::foundation-model/meta.llama3-2-1b-instruct-v1:0"}},
			},
			{
				InferenceProfileID: "us.anthropic.claude-legacy",
				Status:             "LEGACY",
			},
		},
	}

	t.Run("lists active profile IDs with foundation metadata", func(t *testing.T) {
		resp := schemas.BifrostListModelsResponse{Data: profiles.ToBifrostModels(schemas.Bedrock, testListPipeline(schemas.WhiteList{"*"}, nil), map[string]bool{}, foundation, false)}
		assert.Equal(t, []string{
			"bedrock/us.anthropic.claude-sonnet-4-6",
			"bedrock/global.anthropic.claude-sonnet-4-6",
			"bedrock/us.meta.llama3-2-1b-instruct-v1:0",
		}, modelIDs(resp.Data))

		us := resp.Data[0]
		require.NotNil(t, us.Name)
		assert.Equal(t, "US Anthropic Claude Sonnet 4.6", *us.Name)
		require.NotNil(t, us.OwnedBy)
		assert.Equal(t, "Anthropic", *us.OwnedBy)
		require.NotNil(t, us.Architecture)
		assert.Equal(t, []string{"TEXT", "IMAGE"}, us.Architecture.InputModalities)

		// Foundation model not in ListFoundationModels: listed, without inherited metadata.
		assert.Nil(t, resp.Data[2].OwnedBy)
		assert.Nil(t, resp.Data[2].Architecture)
	})

	t.Run("requireFoundationModel drops profiles whose foundation model was filtered out", func(t *testing.T) {
		resp := schemas.BifrostListModelsResponse{Data: profiles.ToBifrostModels(schemas.Bedrock, testListPipeline(schemas.WhiteList{"*"}, nil), map[string]bool{}, foundation, true)}
		assert.Equal(t, []string{
			"bedrock/us.anthropic.claude-sonnet-4-6",
			"bedrock/global.anthropic.claude-sonnet-4-6",
		}, modelIDs(resp.Data))
	})

	t.Run("key allowlist and blacklist apply to profile IDs", func(t *testing.T) {
		resp := schemas.BifrostListModelsResponse{Data: profiles.ToBifrostModels(schemas.Bedrock, testListPipeline(schemas.WhiteList{"us.anthropic.claude-sonnet-4-6", "global.anthropic.claude-sonnet-4-6"}, schemas.BlackList{"global.anthropic.claude-sonnet-4-6"}), map[string]bool{}, foundation, false)}
		assert.Equal(t, []string{"bedrock/us.anthropic.claude-sonnet-4-6"}, modelIDs(resp.Data))
	})

	t.Run("empty allowlist lists nothing", func(t *testing.T) {
		assert.Empty(t, profiles.ToBifrostModels(schemas.Bedrock, testListPipeline(nil, nil), map[string]bool{}, foundation, false))
	})

	t.Run("skips IDs an earlier source already listed and marks the ones it keeps", func(t *testing.T) {
		included := map[string]bool{"us.anthropic.claude-sonnet-4-6": true}
		models := profiles.ToBifrostModels(schemas.Bedrock, testListPipeline(schemas.WhiteList{"*"}, nil), included, foundation, false)
		assert.Equal(t, []string{
			"bedrock/global.anthropic.claude-sonnet-4-6",
			"bedrock/us.meta.llama3-2-1b-instruct-v1:0",
		}, modelIDs(models))
		assert.True(t, included["global.anthropic.claude-sonnet-4-6"])
	})
}

// newListModelsServer serves ListFoundationModels and a two-page ListInferenceProfiles whose
// contents depend on the bearer key, standing in for one Bedrock control plane per region.
// Mantle /v1/models lists one Mantle-only model that ListFoundationModels does not return.
func newListModelsServer(t *testing.T, profileStatus int) (*httptest.Server, func() []string) {
	t.Helper()
	// One handler goroutine runs per key, so the recorded queries are guarded.
	var mu sync.Mutex
	var profileQueries []string
	profilesByKey := map[string][2]string{
		"Bearer us-key": {
			`{"inferenceProfileSummaries":[{"inferenceProfileId":"us.anthropic.claude-sonnet-4-6","inferenceProfileName":"US Claude Sonnet 4.6","status":"ACTIVE","type":"SYSTEM_DEFINED","models":[{"modelArn":"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-sonnet-4-6"}]}],"nextToken":"page2"}`,
			`{"inferenceProfileSummaries":[{"inferenceProfileId":"global.anthropic.claude-sonnet-4-6","inferenceProfileName":"Global Claude Sonnet 4.6","status":"ACTIVE","type":"SYSTEM_DEFINED","models":[{"modelArn":"arn:aws:bedrock:::foundation-model/anthropic.claude-sonnet-4-6"}]}]}`,
		},
		"Bearer eu-key": {
			`{"inferenceProfileSummaries":[{"inferenceProfileId":"eu.anthropic.claude-sonnet-4-6","inferenceProfileName":"EU Claude Sonnet 4.6","status":"ACTIVE","type":"SYSTEM_DEFINED","models":[{"modelArn":"arn:aws:bedrock:eu-west-1::foundation-model/anthropic.claude-sonnet-4-6"}]}],"nextToken":"page2"}`,
			`{"inferenceProfileSummaries":[{"inferenceProfileId":"global.anthropic.claude-sonnet-4-6","inferenceProfileName":"Global Claude Sonnet 4.6","status":"ACTIVE","type":"SYSTEM_DEFINED","models":[{"modelArn":"arn:aws:bedrock:::foundation-model/anthropic.claude-sonnet-4-6"}]}]}`,
		},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/foundation-models":
			if bp := r.URL.Query().Get("byProvider"); bp != "" && bp != "Anthropic" {
				_, _ = w.Write([]byte(`{"modelSummaries":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"modelSummaries":[{"modelId":"anthropic.claude-sonnet-4-6","modelName":"Claude Sonnet 4.6","providerName":"Anthropic","inputModalities":["TEXT"],"outputModalities":["TEXT"],"inferenceTypesSupported":["INFERENCE_PROFILE"]}]}`))
		case "/inference-profiles":
			mu.Lock()
			profileQueries = append(profileQueries, r.URL.RawQuery)
			mu.Unlock()
			if profileStatus != http.StatusOK {
				w.WriteHeader(profileStatus)
				_, _ = w.Write([]byte(`{"message":"not authorized to perform bedrock:ListInferenceProfiles"}`))
				return
			}
			pages := profilesByKey[r.Header.Get("Authorization")]
			if r.URL.Query().Get("nextToken") == "page2" {
				_, _ = w.Write([]byte(pages[1]))
				return
			}
			_, _ = w.Write([]byte(pages[0]))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"openai.gpt-5.6-sol","object":"model","owned_by":"openai","created":1767225600}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), profileQueries...)
	}
}

func listModelsTestKey(value, region string) schemas.Key {
	return schemas.Key{
		ID:               value,
		Value:            *schemas.NewSecretVar(value),
		Models:           schemas.WhiteList{"*"},
		BedrockKeyConfig: &schemas.BedrockKeyConfig{Region: schemas.NewSecretVar(region)},
	}
}

func TestListModels_MergesInferenceProfiles(t *testing.T) {
	t.Run("single key lists bare and cross-region IDs across pages", func(t *testing.T) {
		ts, profileQueries := newListModelsServer(t, http.StatusOK)
		p := newTestProviderWithServer(t, ts)

		resp, bifrostErr := p.listModelsByKey(testBedrockCtx(), listModelsTestKey("us-key", "us-east-1"), &schemas.BifrostListModelsRequest{Provider: schemas.Bedrock})
		require.Nil(t, bifrostErr)
		assert.ElementsMatch(t, []string{
			"bedrock/anthropic.claude-sonnet-4-6",
			"bedrock/us.anthropic.claude-sonnet-4-6",
			"bedrock/global.anthropic.claude-sonnet-4-6",
			"bedrock/openai.gpt-5.6-sol",
		}, modelIDs(resp.Data))
		queries := profileQueries()
		require.Len(t, queries, 2)
		assert.Contains(t, queries[0], "type=SYSTEM_DEFINED")
		assert.Contains(t, queries[1], "nextToken=page2")
	})

	t.Run("a key with no Bedrock settings lists from the default region", func(t *testing.T) {
		ts, _ := newListModelsServer(t, http.StatusOK)
		p := newTestProviderWithServer(t, ts)

		key := listModelsTestKey("us-key", "")
		key.BedrockKeyConfig = nil
		resp, bifrostErr := p.ListModels(testBedrockCtx(), []schemas.Key{key}, &schemas.BifrostListModelsRequest{Provider: schemas.Bedrock})
		require.Nil(t, bifrostErr)
		assert.Contains(t, modelIDs(resp.Data), "bedrock/us.anthropic.claude-sonnet-4-6")
	})

	t.Run("us and eu keys list both geo profiles and one global", func(t *testing.T) {
		ts, _ := newListModelsServer(t, http.StatusOK)
		p := newTestProviderWithServer(t, ts)

		resp, bifrostErr := p.ListModels(testBedrockCtx(), []schemas.Key{
			listModelsTestKey("us-key", "us-east-1"),
			listModelsTestKey("eu-key", "eu-west-1"),
		}, &schemas.BifrostListModelsRequest{Provider: schemas.Bedrock})
		require.Nil(t, bifrostErr)
		assert.Equal(t, []string{
			"bedrock/anthropic.claude-sonnet-4-6",
			"bedrock/eu.anthropic.claude-sonnet-4-6",
			"bedrock/global.anthropic.claude-sonnet-4-6",
			"bedrock/openai.gpt-5.6-sol",
			"bedrock/us.anthropic.claude-sonnet-4-6",
		}, modelIDs(resp.Data))
	})

	t.Run("profiles access denied still returns foundation models", func(t *testing.T) {
		ts, _ := newListModelsServer(t, http.StatusForbidden)
		p := newTestProviderWithServer(t, ts)

		resp, bifrostErr := p.listModelsByKey(testBedrockCtx(), listModelsTestKey("us-key", "us-east-1"), &schemas.BifrostListModelsRequest{Provider: schemas.Bedrock})
		require.Nil(t, bifrostErr)
		assert.Equal(t, []string{"bedrock/anthropic.claude-sonnet-4-6", "bedrock/openai.gpt-5.6-sol"}, modelIDs(resp.Data))
	})

	t.Run("by* filters keep only profiles of surviving foundation models", func(t *testing.T) {
		ts, _ := newListModelsServer(t, http.StatusOK)
		p := newTestProviderWithServer(t, ts)

		resp, bifrostErr := p.listModelsByKey(testBedrockCtx(), listModelsTestKey("us-key", "us-east-1"), &schemas.BifrostListModelsRequest{
			Provider:    schemas.Bedrock,
			ExtraParams: map[string]any{"byProvider": "Meta"},
		})
		require.Nil(t, bifrostErr)
		for _, id := range modelIDs(resp.Data) {
			assert.NotContains(t, id, "anthropic.claude-sonnet-4-6", "profile of a filtered-out foundation model was listed")
		}
	})

	// A key allowlist naming a model that only a later source lists must get that source's entry,
	// not the allowlist backfill placeholder (generated name, no owner or modalities).
	t.Run("explicit profile allowlist keeps the fetched profile metadata", func(t *testing.T) {
		ts, _ := newListModelsServer(t, http.StatusOK)
		p := newTestProviderWithServer(t, ts)
		key := listModelsTestKey("us-key", "us-east-1")
		key.Models = schemas.WhiteList{"us.anthropic.claude-sonnet-4-6"}

		resp, bifrostErr := p.listModelsByKey(testBedrockCtx(), key, &schemas.BifrostListModelsRequest{Provider: schemas.Bedrock})
		require.Nil(t, bifrostErr)
		require.Equal(t, []string{"bedrock/us.anthropic.claude-sonnet-4-6"}, modelIDs(resp.Data))
		m := resp.Data[0]
		require.NotNil(t, m.Name)
		assert.Equal(t, "US Claude Sonnet 4.6", *m.Name)
		require.NotNil(t, m.OwnedBy)
		assert.Equal(t, "Anthropic", *m.OwnedBy)
		assert.NotNil(t, m.Architecture)
	})

	t.Run("alias to a profile carries the fetched profile metadata", func(t *testing.T) {
		ts, _ := newListModelsServer(t, http.StatusOK)
		p := newTestProviderWithServer(t, ts)
		key := listModelsTestKey("us-key", "us-east-1")
		key.Models = schemas.WhiteList{"sonnet-profile"}
		key.Aliases = schemas.KeyAliases{"sonnet-profile": {ModelID: "us.anthropic.claude-sonnet-4-6"}}

		resp, bifrostErr := p.listModelsByKey(testBedrockCtx(), key, &schemas.BifrostListModelsRequest{Provider: schemas.Bedrock})
		require.Nil(t, bifrostErr)
		require.Equal(t, []string{"bedrock/sonnet-profile"}, modelIDs(resp.Data))
		m := resp.Data[0]
		require.NotNil(t, m.Alias)
		assert.Equal(t, "us.anthropic.claude-sonnet-4-6", *m.Alias)
		require.NotNil(t, m.Name)
		assert.Equal(t, "US Claude Sonnet 4.6", *m.Name)
		require.NotNil(t, m.OwnedBy)
		assert.Equal(t, "Anthropic", *m.OwnedBy)
	})

	t.Run("explicit mantle allowlist keeps the mantle entry", func(t *testing.T) {
		ts, _ := newListModelsServer(t, http.StatusOK)
		p := newTestProviderWithServer(t, ts)
		key := listModelsTestKey("us-key", "us-east-1")
		key.Models = schemas.WhiteList{"openai.gpt-5.6-sol"}

		resp, bifrostErr := p.listModelsByKey(testBedrockCtx(), key, &schemas.BifrostListModelsRequest{Provider: schemas.Bedrock})
		require.Nil(t, bifrostErr)
		require.Equal(t, []string{"bedrock/openai.gpt-5.6-sol"}, modelIDs(resp.Data))
		require.NotNil(t, resp.Data[0].OwnedBy)
		assert.Equal(t, "openai", *resp.Data[0].OwnedBy)
		assert.NotNil(t, resp.Data[0].Created)
	})

	t.Run("allowlisted profile is still backfilled when profiles are denied", func(t *testing.T) {
		ts, _ := newListModelsServer(t, http.StatusForbidden)
		p := newTestProviderWithServer(t, ts)
		key := listModelsTestKey("us-key", "us-east-1")
		key.Models = schemas.WhiteList{"us.anthropic.claude-sonnet-4-6"}

		resp, bifrostErr := p.listModelsByKey(testBedrockCtx(), key, &schemas.BifrostListModelsRequest{Provider: schemas.Bedrock})
		require.Nil(t, bifrostErr)
		require.Equal(t, []string{"bedrock/us.anthropic.claude-sonnet-4-6"}, modelIDs(resp.Data))
		assert.Nil(t, resp.Data[0].OwnedBy)
	})

	// Aliases differing only by case are distinct IDs on /v1/models, as they were before the
	// per-source filters shared one dedup set; only backfill compares case-insensitively.
	t.Run("case-variant aliases to the same model are both listed", func(t *testing.T) {
		ts, _ := newListModelsServer(t, http.StatusOK)
		p := newTestProviderWithServer(t, ts)
		key := listModelsTestKey("us-key", "us-east-1")
		key.Aliases = schemas.KeyAliases{
			"Fast": {ModelID: "anthropic.claude-sonnet-4-6"},
			"fast": {ModelID: "anthropic.claude-sonnet-4-6"},
		}

		resp, bifrostErr := p.listModelsByKey(testBedrockCtx(), key, &schemas.BifrostListModelsRequest{Provider: schemas.Bedrock})
		require.Nil(t, bifrostErr)
		ids := modelIDs(resp.Data)
		for _, id := range []string{"bedrock/Fast", "bedrock/fast", "bedrock/anthropic.claude-sonnet-4-6"} {
			count := 0
			for _, got := range ids {
				if got == id {
					count++
				}
			}
			assert.Equal(t, 1, count, "%s should be listed once in %v", id, ids)
		}
	})
}

// BenchmarkBedrockListModelsConversion measures the per-key conversion work in listModelsByKey at
// roughly the us-east-1 catalog size (128 foundation models, 107 profiles, 30 Mantle models).
// "without profiles" is the same merge with no profile source, the shape before profiles were listed.
func BenchmarkBedrockListModelsConversion(b *testing.B) {
	foundation := &BedrockListModelsResponse{}
	for i := range 128 {
		id := fmt.Sprintf("vendor.model-%d-v1:0", i)
		foundation.ModelSummaries = append(foundation.ModelSummaries, BedrockModel{ModelID: id, ModelName: id, ProviderName: "Vendor", InputModalities: []string{"TEXT"}, OutputModalities: []string{"TEXT"}})
	}
	profiles := &BedrockListInferenceProfilesResponse{}
	for i := range 107 {
		id := fmt.Sprintf("vendor.model-%d-v1:0", i%len(foundation.ModelSummaries))
		prefix := "us."
		if i%3 == 0 {
			prefix = "global."
		}
		profiles.InferenceProfileSummaries = append(profiles.InferenceProfileSummaries, BedrockInferenceProfileSummary{
			InferenceProfileID:   prefix + id,
			InferenceProfileName: "US " + id,
			Status:               "ACTIVE",
			Models:               []BedrockInferenceProfileModel{{ModelArn: "arn:aws:bedrock:us-east-1::foundation-model/" + id}},
		})
	}
	mantle := &openai.OpenAIListModelsResponse{}
	for i := range 30 {
		mantle.Data = append(mantle.Data, openai.OpenAIModel{ID: fmt.Sprintf("openai.mantle-%d", i), OwnedBy: "openai"})
	}

	run := func(b *testing.B, withProfiles bool) {
		b.ReportAllocs()
		for b.Loop() {
			pipeline := testListPipeline(schemas.WhiteList{"*"}, nil)
			included := make(map[string]bool)
			data := foundation.ToBifrostModels(schemas.Bedrock, pipeline, included)
			if withProfiles {
				foundationModels := make(map[string]*BedrockModel, len(foundation.ModelSummaries))
				for i := range foundation.ModelSummaries {
					foundationModels[foundation.ModelSummaries[i].ModelID] = &foundation.ModelSummaries[i]
				}
				data = append(data, profiles.ToBifrostModels(schemas.Bedrock, pipeline, included, foundationModels, false)...)
			}
			data = append(data, toBifrostMantleModels(mantle, schemas.Bedrock, pipeline, included)...)
			data = append(data, pipeline.BackfillModels(included)...)
			if len(data) == 0 {
				b.Fatal("no models converted")
			}
		}
	}
	b.Run("without profiles", func(b *testing.B) { run(b, false) })
	b.Run("with profiles", func(b *testing.B) { run(b, true) })
}
