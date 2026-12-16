package handlers

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/valyala/fasthttp"
)

// newestTestHandler serves two providers whose list-models responses were
// cached with creation times, plus one model without a time.
func newestTestHandler(t testing.TB) *ProviderHandler {
	catalog := catalogForTest(t, nil)
	catalog.UpsertLiveFromResponse(schemas.OpenAI, "key-a", false, &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "openai/synthetic-old", Created: schemas.Ptr(int64(100))},
		{ID: "openai/synthetic-new", Created: schemas.Ptr(int64(300))},
		{ID: "openai/synthetic-mid", Created: schemas.Ptr(int64(200))},
		{ID: "openai/synthetic-untimed"},
	}})
	catalog.UpsertLiveFromResponse(schemas.Mistral, "key-m", false, &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "mistral/synthetic-a", Created: schemas.Ptr(int64(9999))},
	}})
	return &ProviderHandler{
		config: libtest.FileOnly(t, libtest.WithSettings(t, &lib.Config{ModelCatalog: catalog}, libtest.Settings{Client: &configstore.ClientConfig{}}), map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.OpenAI:  {},
			schemas.Mistral: {},
		}, map[schemas.ModelProvider][]schemas.Key{
			schemas.OpenAI:  {{ID: "key-a"}},
			schemas.Mistral: {{ID: "key-m"}},
		}),
		manager: &mockProviderManager{filtered: map[schemas.ModelProvider][]string{
			schemas.OpenAI:  {"synthetic-old", "synthetic-new", "synthetic-mid", "synthetic-untimed"},
			schemas.Mistral: {"synthetic-a"},
		}},
	}
}

// callNewestModels sends GET /api/models/newest with query and decodes the answer.
func callNewestModels(t *testing.T, h *ProviderHandler, query string) (int, []NewestModel) {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/models/newest?" + query)
	h.listNewestModels(ctx)
	var body ListNewestModelsResponse
	if ctx.Response.StatusCode() == fasthttp.StatusOK {
		if err := json.Unmarshal(ctx.Response.Body(), &body); err != nil {
			t.Fatal(err)
		}
	}
	return ctx.Response.StatusCode(), body.Models
}

// TestListNewestModels returns each requested provider's newest models, in
// the requested provider order, comparing times only within a provider.
func TestListNewestModels(t *testing.T) {
	h := newestTestHandler(t)
	status, models := callNewestModels(t, h, "providers=openai,mistral&limit=2")
	if status != fasthttp.StatusOK {
		t.Fatalf("status = %d", status)
	}
	want := []NewestModel{
		{Name: "synthetic-new", Provider: "openai", Created: 300},
		{Name: "synthetic-mid", Provider: "openai", Created: 200},
		{Name: "synthetic-a", Provider: "mistral", Created: 9999},
	}
	if len(models) != len(want) {
		t.Fatalf("models = %+v, want %+v", models, want)
	}
	for i := range want {
		if models[i] != want[i] {
			t.Fatalf("models = %+v, want %+v", models, want)
		}
	}

	// A model the provider reported no time for lists last with created 0.
	_, models = callNewestModels(t, h, "providers=openai&limit=4")
	untimed := NewestModel{Name: "synthetic-untimed", Provider: "openai", Created: 0}
	if len(models) != 4 || models[3] != untimed {
		t.Fatalf("models = %+v, want %+v last", models, untimed)
	}
}

// TestListNewestModelsUnfilteredReadsUnfilteredTimes orders an unfiltered
// listing by the unfiltered entries' times, so a model the key's rules hide
// from the filtered entry still ranks by the time the provider reported.
func TestListNewestModelsUnfilteredReadsUnfilteredTimes(t *testing.T) {
	h := newestTestHandler(t)
	h.config.ModelCatalog.UpsertLiveFromResponse(schemas.OpenAI, "key-a", true, &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "openai/synthetic-new", Created: schemas.Ptr(int64(300))},
		{ID: "openai/synthetic-hidden", Created: schemas.Ptr(int64(500))},
	}})
	h.manager.(*mockProviderManager).unfiltered = map[schemas.ModelProvider][]string{
		schemas.OpenAI: {"synthetic-new", "synthetic-hidden"},
	}
	status, models := callNewestModels(t, h, "providers=openai&unfiltered=true&limit=1")
	if status != fasthttp.StatusOK {
		t.Fatalf("status = %d", status)
	}
	want := NewestModel{Name: "synthetic-hidden", Provider: "openai", Created: 500}
	if len(models) != 1 || models[0] != want {
		t.Fatalf("models = %+v, want [%+v]", models, want)
	}
}

// BenchmarkListNewestModels measures one request over three providers that
// each cache 300 timed models, about the size of a real list-models response.
// Each provider has a key ID of its own, so all three keep their key in the
// live store, which holds one record per key ID.
func BenchmarkListNewestModels(b *testing.B) {
	providers := []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, schemas.Mistral}
	catalog := catalogForTest(b, nil)
	filtered := make(map[schemas.ModelProvider][]string, len(providers))
	configs := make(map[schemas.ModelProvider]configstore.ProviderConfig, len(providers))
	keys := make(map[schemas.ModelProvider][]schemas.Key, len(providers))
	for _, provider := range providers {
		data := make([]schemas.Model, 0, 300)
		for i := range 300 {
			name := fmt.Sprintf("synthetic-%d", i)
			data = append(data, schemas.Model{ID: string(provider) + "/" + name, Created: schemas.Ptr(int64(i))})
			filtered[provider] = append(filtered[provider], name)
		}
		keyID := "key-" + string(provider)
		catalog.UpsertLiveFromResponse(provider, keyID, false, &schemas.BifrostListModelsResponse{Data: data})
		configs[provider] = configstore.ProviderConfig{}
		keys[provider] = []schemas.Key{{ID: keyID}}
	}
	h := &ProviderHandler{
		config:  libtest.FileOnly(b, libtest.WithSettings(b, &lib.Config{ModelCatalog: catalog}, libtest.Settings{Client: &configstore.ClientConfig{}}), configs, keys),
		manager: &mockProviderManager{filtered: filtered},
	}
	ctx := &fasthttp.RequestCtx{}
	b.ReportAllocs()
	for b.Loop() {
		ctx.Request.SetRequestURI("/api/models/newest?providers=openai,anthropic,mistral")
		ctx.Response.Reset()
		h.listNewestModels(ctx)
	}
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		b.Fatalf("status = %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

// TestListNewestModelsRejectsBadInput refuses a missing provider list and a
// limit outside 1..50 instead of guessing.
func TestListNewestModelsRejectsBadInput(t *testing.T) {
	h := newestTestHandler(t)
	for _, query := range []string{"", "providers=openai&limit=0", "providers=openai&limit=51", "providers=openai&limit=x"} {
		if status, _ := callNewestModels(t, h, query); status != fasthttp.StatusBadRequest {
			t.Fatalf("%q: status = %d, want 400", query, status)
		}
	}
}
