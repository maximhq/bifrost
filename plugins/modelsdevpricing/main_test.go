package modelsdevpricing

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
)

type fakeCatalog struct {
	providers []schemas.ModelProvider
	models    map[schemas.ModelProvider][]string
	upstream  map[string]*datasheet.Entry
	saved     []configstoreTables.TableDatasheetOverride
	deleted   []string
}

func (f *fakeCatalog) ConfiguredProviders() []schemas.ModelProvider { return f.providers }

func (f *fakeCatalog) GetModelsForProvider(p schemas.ModelProvider) []string {
	return f.models[p]
}

func (f *fakeCatalog) GetPricingEntryForModel(model string, p schemas.ModelProvider) *datasheet.Entry {
	return f.upstream[string(p)+"/"+model]
}

func (f *fakeCatalog) SaveDatasheetOverride(_ context.Context, row *configstoreTables.TableDatasheetOverride) error {
	f.saved = append(f.saved, *row)
	return nil
}

func (f *fakeCatalog) DeleteDatasheetOverride(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

type fakeOverrideStore struct {
	rows []configstoreTables.TableDatasheetOverride
}

func (f fakeOverrideStore) GetDatasheetOverrides(context.Context) ([]configstoreTables.TableDatasheetOverride, error) {
	return f.rows, nil
}

func testPlugin(c Catalog) *Plugin {
	return &Plugin{
		cfg:     Config{}.resolved(),
		logger:  bifrost.NewNoOpLogger(),
		catalog: c,
		store:   fakeOverrideStore{},
	}
}

func TestFetchCatalogFromFile(t *testing.T) {
	path, err := filepath.Abs(filepath.Join("testdata", "models-dev.json"))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := fetchCatalog(context.Background(), "file://"+filepath.ToSlash(path))
	if err != nil {
		t.Fatalf("fetchCatalog: %v", err)
	}
	if _, ok := payload["openai"].Models["gpt-4o"]; !ok {
		t.Fatal("fixture did not decode gpt-4o")
	}
	if len(payload["openai"].Models) != 2 {
		t.Fatalf("expected 2 openai models, got %d", len(payload["openai"].Models))
	}
}

func TestPricingPatchConvertsPerMillionRates(t *testing.T) {
	path, err := filepath.Abs(filepath.Join("testdata", "models-dev.json"))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := fetchCatalog(context.Background(), "file://"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	m := payload["openai"].Models["gpt-4o"]
	patch := pricingPatch(m)

	for key, want := range map[string]float64{
		"input_cost_per_token":                          2.5e-6,
		"output_cost_per_token":                         10e-6,
		"cache_read_input_token_cost":                   1.25e-6,
		"cache_creation_input_token_cost":               5e-6,
		"input_cost_per_token_above_200k_tokens":        5e-6,
		"output_cost_per_token_above_200k_tokens":       20e-6,
		"cache_read_input_token_cost_above_200k_tokens": 2.5e-6,
	} {
		got, ok := patch[key].(float64)
		if !ok || got != want {
			t.Errorf("%s = %v, want %v", key, patch[key], want)
		}
	}
	if patch["context_length"] != 128000 || patch["max_output_tokens"] != 16384 {
		t.Errorf("limits not converted: %v", patch)
	}
	if _, ok := patch["is_deprecated"]; ok {
		t.Error("non-deprecated model must not set is_deprecated")
	}

	raw, err := marshalPatch(patch)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != len(patch) {
		t.Fatalf("marshal lost fields: %s", raw)
	}
	// Sorted output is required for stable change detection.
	if !strings.HasPrefix(string(raw), `{"cache_creation_input_token_cost"`) {
		t.Errorf("patch is not sorted: %s", raw)
	}
}

// The upstream Bifrost datasheet row "gpt-4o" (provider openai, mode chat)
// carries input_cost_per_token=0.0000025, output_cost_per_token=0.00001 and
// cache_read_input_token_cost=0.00000125 — the per-million rates 2.5, 10 and
// 1.25 divided once. A patch must never carry the per-million magnitude.
func TestPricingPatchMatchesBifrostPerTokenScale(t *testing.T) {
	path, err := filepath.Abs(filepath.Join("testdata", "models-dev.json"))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := fetchCatalog(context.Background(), "file://"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	patch := pricingPatch(payload["openai"].Models["gpt-4o"])

	for key, want := range map[string]float64{
		"input_cost_per_token":        0.0000025,
		"output_cost_per_token":       0.00001,
		"cache_read_input_token_cost": 0.00000125,
	} {
		got, ok := patch[key].(float64)
		if !ok || math.Abs(got-want) > 1e-15 {
			t.Errorf("%s = %v, want Bifrost per-token value %v", key, patch[key], want)
		}
	}
	for key, value := range patch {
		if strings.Contains(key, "cost") && !strings.HasSuffix(key, "is_deprecated") {
			if rate, ok := value.(float64); ok && rate >= 1 {
				t.Errorf("%s = %v still looks like a per-million rate", key, rate)
			}
		}
	}
}

func TestFindModelAndProviderMapping(t *testing.T) {
	if id, ok := modelsDevProviderID(schemas.Bedrock); !ok || id != "amazon-bedrock" {
		t.Errorf("bedrock maps to %q (%v)", id, ok)
	}
	if id, ok := modelsDevProviderID(schemas.Gemini); !ok || id != "google" {
		t.Errorf("gemini maps to %q (%v)", id, ok)
	}
	if _, ok := modelsDevProviderID(schemas.Ollama); ok {
		t.Error("unmapped provider must be skipped")
	}
	if id, ok := modelsDevProviderID(schemas.OpencodeZen); !ok || id != "opencode" {
		t.Errorf("opencode-zen maps to %q (%v)", id, ok)
	}
	if id, ok := modelsDevProviderID(schemas.OpencodeGo); !ok || id != "opencode-go" {
		t.Errorf("opencode-go maps to %q (%v)", id, ok)
	}

	provider := modelsDevProvider{Models: map[string]modelsDevModel{
		"claude-3-5-sonnet": {ID: "claude-3-5-sonnet", CanonicalModelID: "anthropic/claude-3-5-sonnet"},
	}}
	if key, _, ok := findModel("anthropic", provider, "anthropic/claude-3-5-sonnet"); !ok || key != "claude-3-5-sonnet" {
		t.Errorf("prefixed model lookup failed: %q %v", key, ok)
	}
	if _, _, ok := findModel("anthropic", provider, "no-such-model"); ok {
		t.Error("unknown model must not match")
	}
}

func TestDesiredOverridesOnlyForEnabledTextModels(t *testing.T) {
	path, err := filepath.Abs(filepath.Join("testdata", "models-dev.json"))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := fetchCatalog(context.Background(), "file://"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	catalog := &fakeCatalog{
		providers: []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, schemas.Ollama, schemas.OpencodeZen, schemas.OpencodeGo},
		models: map[schemas.ModelProvider][]string{
			schemas.OpenAI:      {"gpt-4o", "dall-e-3"},
			schemas.Anthropic:   {"claude-3-5-sonnet"},
			schemas.Ollama:      {"llama3"},
			schemas.OpencodeZen: {"claude-3-5-haiku"},
			schemas.OpencodeGo:  {"glm-5.3"},
		},
	}
	p := testPlugin(catalog)
	desired, err := p.desiredOverrides(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(desired) != 4 {
		t.Fatalf("expected 4 desired overrides, got %d: %v", len(desired), desired)
	}
	for _, target := range []string{
		"openai|gpt-4o|chat",
		"anthropic|claude-3-5-sonnet|chat",
		"opencode-zen|claude-3-5-haiku|chat",
		"opencode-go|glm-5.3|chat",
	} {
		if _, ok := desired[target]; !ok {
			t.Errorf("missing override for %s; got %v", target, desired)
		}
	}
	for target, row := range desired {
		if row.Mode != "chat" {
			t.Errorf("unexpected mode %q for %s", row.Mode, target)
		}
		if row.Provider == string(schemas.Ollama) || row.Model == "dall-e-3" {
			t.Errorf("disabled/unmapped/image model leaked into desired set: %s", target)
		}
	}
}

func TestApplyOverridesOverwritesAndPrunes(t *testing.T) {
	patch, err := marshalPatch(map[string]any{"input_cost_per_token": 2.5e-6})
	if err != nil {
		t.Fatal(err)
	}
	otherPatch, err := marshalPatch(map[string]any{"input_cost_per_token": 1e-6})
	if err != nil {
		t.Fatal(err)
	}

	desired := map[string]configstoreTables.TableDatasheetOverride{
		"openai|gpt-4o|chat": {
			ID: overrideID("openai", "gpt-4o", "chat"), Provider: "openai", Model: "gpt-4o", Mode: "chat", PricingPatch: patch,
		},
	}
	stored := []configstoreTables.TableDatasheetOverride{
		// Same target, user-owned: must be replaced so ownership is trackable.
		{ID: "user-uuid", Provider: "openai", Model: "gpt-4o", Mode: "chat", PricingPatch: otherPatch},
		// Owned by the plugin but no longer desired: must be pruned.
		{ID: overrideID("openai", "gpt-3.5", "chat"), Provider: "openai", Model: "gpt-3.5", Mode: "chat", PricingPatch: patch},
		// Unrelated user override: must be left alone.
		{ID: "other-uuid", Provider: "openai", Model: "gpt-4o-mini", Mode: "chat", PricingPatch: patch},
	}

	catalog := &fakeCatalog{}
	p := testPlugin(catalog)
	created, updated, deleted, failures := p.applyOverrides(context.Background(), desired, stored)
	if failures != 0 || created != 0 || updated != 1 || deleted != 1 {
		t.Fatalf("created=%d updated=%d deleted=%d failures=%d", created, updated, deleted, failures)
	}
	if len(catalog.deleted) != 2 || catalog.deleted[0] != "user-uuid" || catalog.deleted[1] != overrideID("openai", "gpt-3.5", "chat") {
		t.Errorf("unexpected deletes: %v", catalog.deleted)
	}
	if len(catalog.saved) != 1 || catalog.saved[0].ID != overrideID("openai", "gpt-4o", "chat") {
		t.Errorf("unexpected saves: %v", catalog.saved)
	}
}

func TestApplyOverridesSkipsUnchangedOwnedRow(t *testing.T) {
	patch, err := marshalPatch(map[string]any{"input_cost_per_token": 2.5e-6})
	if err != nil {
		t.Fatal(err)
	}
	row := configstoreTables.TableDatasheetOverride{
		ID: overrideID("openai", "gpt-4o", "chat"), Provider: "openai", Model: "gpt-4o", Mode: "chat", PricingPatch: patch,
	}
	catalog := &fakeCatalog{}
	p := testPlugin(catalog)
	created, updated, deleted, failures := p.applyOverrides(context.Background(),
		map[string]configstoreTables.TableDatasheetOverride{"openai|gpt-4o|chat": row},
		[]configstoreTables.TableDatasheetOverride{row})
	if created+updated+deleted+failures != 0 {
		t.Fatalf("unchanged row was rewritten: %d %d %d %d", created, updated, deleted, failures)
	}
}

// TestTriggerRunsSyncWithoutWaitingForInterval pins the on-demand path: after
// the boot sync, a Trigger must run another sync at once even though the
// periodic interval is a day away.
func TestTriggerRunsSyncWithoutWaitingForInterval(t *testing.T) {
	fetched := make(chan struct{}, 2)
	p := testPlugin(&fakeCatalog{})
	p.trigger = make(chan struct{}, 1)
	p.fetch = func(context.Context, string) (modelsDevPayload, error) {
		fetched <- struct{}{}
		return modelsDevPayload{}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.run(ctx)
	}()

	waitFetch := func() {
		t.Helper()
		select {
		case <-fetched:
		case <-time.After(2 * time.Second):
			t.Fatal("sync did not run")
		}
	}
	waitFetch() // boot sync
	p.Trigger()
	waitFetch() // triggered sync

	cancel()
	<-done
}

// TestTriggerCoalescesAndIsSafeBeforeInit pins that Trigger never blocks: a
// burst collapses into one pending sync, and a plugin whose run loop was never
// started (nil channel) ignores it.
func TestTriggerCoalescesAndIsSafeBeforeInit(t *testing.T) {
	var unstarted Plugin
	unstarted.Trigger()

	p := testPlugin(nil)
	p.trigger = make(chan struct{}, 1)
	p.Trigger()
	p.Trigger()
	if got := len(p.trigger); got != 1 {
		t.Fatalf("pending triggers = %d, want 1", got)
	}
}

func BenchmarkNoOpHooks(b *testing.B) {
	p := &Plugin{}
	req := &schemas.BifrostRequest{}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = p.PreRequestHook(nil, req)
		_, _, _ = p.PreLLMHook(nil, req)
		_, _, _ = p.PostLLMHook(nil, nil, nil)
	}
}
