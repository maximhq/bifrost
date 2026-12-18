package modelcatalog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
)

// benchCatalog builds a catalog at roughly production scale: nProviders each
// serving nModels, with versioned model ids so BaseModelName does real work.
// Every provider gets an unrestricted ["*"] allowlist so IsModelAllowedForProvider
// takes the GetProvidersForModel path (the hot path in governance/loadbalancer).
func benchCatalog(tb testing.TB, nProviders, nModels int) (*ModelCatalog, []string) {
	tb.Helper()

	var sb strings.Builder
	sb.WriteString("{\n")
	var models []string
	first := true
	kcSnapshot := map[schemas.ModelProvider][]schemas.Key{}
	for p := 0; p < nProviders; p++ {
		provider := fmt.Sprintf("provider%02d", p)
		for m := 0; m < nModels; m++ {
			base := fmt.Sprintf("model-%02d-%03d", p, m)
			// versioned id so BaseModelName -> SplitModelAndVersion does work
			id := base + "-2024-08-06"
			if !first {
				sb.WriteString(",\n")
			}
			first = false
			sb.WriteString(fmt.Sprintf(`  %q: {"provider":%q,"mode":"chat","base_model":%q}`, id, provider, base))
			models = append(models, id)
		}
		kcSnapshot[schemas.ModelProvider(provider)] = []schemas.Key{
			{ID: "k1", Enabled: ptrBool(true), Models: schemas.WhiteList{"*"}},
		}
	}
	sb.WriteString("\n}\n")

	path := filepath.Join(tb.TempDir(), "pricing.json")
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		tb.Fatalf("write pricing: %v", err)
	}
	ds := datasheetForTest(tb, nil, nil, datasheet.Config{URL: "file://" + path})
	if err := ds.LoadFromURLIntoMemory(tb.Context()); err != nil {
		tb.Fatalf("load pricing: %v", err)
	}

	liveModels, kc := stateStoresForTest(tb)
	kc.Replace(kcSnapshot)
	mc := &ModelCatalog{
		datasheet: ds,
		live:      liveModels,
		keyconf:   kc,
		done:      make(chan struct{}),
	}
	withTestCaches(tb, mc)
	return mc, models
}

// rotate returns model ids to query: a small hot set (what a real workload hits
// repeatedly) rather than every distinct model once.
func benchQueryModels(all []string, n int) []string {
	if n > len(all) {
		n = len(all)
	}
	out := make([]string, n)
	// spread the picks across providers
	step := len(all) / n
	if step == 0 {
		step = 1
	}
	for i := 0; i < n; i++ {
		out[i] = all[(i*step)%len(all)]
	}
	return out
}

func BenchmarkProvidersForModel_Uncached(b *testing.B) {
	mc, all := benchCatalog(b, 15, 50)
	q := benchQueryModels(all, 8)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// computeProvidersForModel -> GetModelsForProvider, so flush modelsForProvider
		// each iteration or it stays warm and this stops measuring the pre-cache path.
		clearTable(mc.modelsForProvider)
		_ = mc.computeProvidersForModel(q[i%len(q)])
	}
}

// scale sweep: uncached cost is ~O(providers × models), so it grows with the
// datasheet. Brackets where a real catalog sits.
func BenchmarkProvidersForModel_UncachedScale(b *testing.B) {
	for _, sz := range []struct{ p, m int }{{15, 50}, {20, 100}, {30, 150}, {40, 250}} {
		b.Run(fmt.Sprintf("%dx%d", sz.p, sz.m), func(b *testing.B) {
			mc, all := benchCatalog(b, sz.p, sz.m)
			q := benchQueryModels(all, 8)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				// flush modelsForProvider each iteration so the compute path stays cold
				// (computeProvidersForModel -> GetModelsForProvider is otherwise memoised).
				clearTable(mc.modelsForProvider)
				_ = mc.computeProvidersForModel(q[i%len(q)])
			}
		})
	}
}

func BenchmarkProvidersForModel_Cached(b *testing.B) {
	mc, all := benchCatalog(b, 15, 50)
	q := benchQueryModels(all, 8)
	// warm the memo
	for _, m := range q {
		_ = mc.GetProvidersForModel(m)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = mc.GetProvidersForModel(q[i%len(q)])
	}
}

// BenchmarkProvidersForModel_Unknown measures a lookup of a name no provider serves, in a catalog
// where seven of the fifteen datasheet providers have no keys, as in a gateway that configures some
// of the datasheet's providers. "repeated" asks for one name again and again, as requests naming it
// do; "uncached" drops the providersForModel memo every time, so every provider is asked.
func BenchmarkProvidersForModel_Unknown(b *testing.B) {
	mc, all := benchCatalog(b, 15, 50)
	for p := range 15 {
		provider := schemas.ModelProvider(fmt.Sprintf("provider%02d", p))
		if p >= 8 {
			mc.keyconf.RemoveProvider(provider)
			continue
		}
		models := all[p*50 : (p+1)*50]
		mc.live.Upsert(provider, "k1", false, models, nil)
		mc.live.Upsert(provider, "k1", true, models, nil)
	}
	b.Run("repeated", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = mc.GetProvidersForModel("no-such-model")
		}
	})
	b.Run("uncached", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			clearTable(mc.providersForModel)
			_ = mc.GetProvidersForModel("no-such-model")
		}
	})
}

// IsModelAllowedForProvider with ["*"] is the exact call governance and the
// loadbalancer make per request; measure it uncached vs cached.
func BenchmarkIsModelAllowed_Uncached(b *testing.B) {
	mc, all := benchCatalog(b, 15, 50)
	q := benchQueryModels(all, 8)
	unrestricted := schemas.WhiteList{"*"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		model := q[i%len(q)]
		// bust both memos each iteration to simulate the pre-cache cost:
		// IsModelAllowedForProvider -> computeProvidersForModel -> GetModelsForProvider,
		// so modelsForProvider must be flushed too or it stays warm after iteration 1.
		clearTable(mc.providersForModel)
		clearTable(mc.modelsForProvider)
		_ = mc.IsModelAllowedForProvider(schemas.ModelProvider("provider00"), model, nil, nil, unrestricted)
	}
}

// GetModelsForProvider is the single-provider rebuild the explicit-list branch
// pays per call (uncached today).
func BenchmarkGetModelsForProvider(b *testing.B) {
	mc, _ := benchCatalog(b, 15, 50)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = mc.GetModelsForProvider(schemas.ModelProvider("provider00"))
	}
}

// Measure the recomputation on a cache miss with several vLLM deployments
// among other providers' live entries.
func BenchmarkComputeModelsForProvider_VLLM(b *testing.B) {
	mc, _ := benchCatalog(b, 15, 50)
	for i := range 15 {
		provider := schemas.ModelProvider(fmt.Sprintf("provider%02d", i))
		mc.UpsertLive(provider, "k1", false, []string{fmt.Sprintf("model-%02d-000-2024-08-06", i)})
	}
	keys := make([]schemas.Key, 8)
	for i := range keys {
		servedName := fmt.Sprintf("served-%d", i)
		alias := fmt.Sprintf("alias-%d", i)
		keys[i] = schemas.Key{
			ID:            fmt.Sprintf("vllm-key-%d", i),
			Models:        schemas.WhiteList{"*"},
			Aliases:       schemas.KeyAliases{alias: {ModelID: servedName}},
			VLLMKeyConfig: &schemas.VLLMKeyConfig{ModelName: servedName},
		}
		mc.UpsertLive(schemas.VLLM, keys[i].ID, false, []string{servedName, alias})
		mc.UpsertLive(schemas.VLLM, keys[i].ID, true, []string{servedName, "other"})
	}
	mc.SetKeyConfigForProvider(schemas.VLLM, keys)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = mc.computeModelsForProvider(schemas.VLLM)
	}
}

// Explicit-list IsModelAllowedForProvider: allowedModels holds a specific set,
// not ["*"]. bare-name direct match: option 1 resolves this without touching the
// catalog at all.
func BenchmarkIsModelAllowed_ExplicitList(b *testing.B) {
	mc, all := benchCatalog(b, 15, 50)
	q := benchQueryModels(all, 8)
	// realistic explicit allowlist for provider00: a handful of its own models,
	// including the ones we query.
	explicit := schemas.WhiteList(append([]string{}, q...))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = mc.IsModelAllowedForProvider(schemas.ModelProvider("provider00"), q[i%len(q)], nil, nil, explicit)
	}
}

// bare-name allowlist, model NOT present (deny). No "/" entries, so option 1
// still never touches the catalog.
func BenchmarkIsModelAllowed_ExplicitList_Deny(b *testing.B) {
	mc, all := benchCatalog(b, 15, 50)
	explicit := schemas.WhiteList{"nope-a", "nope-b", "nope-c"}
	q := benchQueryModels(all, 8)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = mc.IsModelAllowedForProvider(schemas.ModelProvider("provider00"), q[i%len(q)], nil, nil, explicit)
	}
}

// provider-prefixed allowlist ("provider00/model..."). This is the one explicit
// shape option 1 cannot make free: it must build the provider catalog once to
// resolve the prefix. Shows the residual cost option 2 would target.
func BenchmarkIsModelAllowed_ExplicitList_Prefixed(b *testing.B) {
	mc, all := benchCatalog(b, 15, 50)
	q := benchQueryModels(all, 8)
	prefixed := make(schemas.WhiteList, len(q))
	for i, m := range q {
		prefixed[i] = "provider00/" + m
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = mc.IsModelAllowedForProvider(schemas.ModelProvider("provider00"), q[i%len(q)], nil, nil, prefixed)
	}
}

func BenchmarkIsModelAllowed_Cached(b *testing.B) {
	mc, all := benchCatalog(b, 15, 50)
	q := benchQueryModels(all, 8)
	unrestricted := schemas.WhiteList{"*"}
	for _, m := range q {
		_ = mc.IsModelAllowedForProvider(schemas.ModelProvider("provider00"), m, nil, nil, unrestricted)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		model := q[i%len(q)]
		_ = mc.IsModelAllowedForProvider(schemas.ModelProvider("provider00"), model, nil, nil, unrestricted)
	}
}
