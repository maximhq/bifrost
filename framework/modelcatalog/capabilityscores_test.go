package modelcatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/stretchr/testify/require"
)

// newTestScores builds an enabled score index over a fresh live store, seeded
// with rows and marked synced so nothing refreshes on its own. Both endpoints
// point at an address that refuses connections.
func newTestScores(tb testing.TB, rows map[string]*schemas.ModelBenchmarks) *capabilityScores {
	tb.Helper()
	live, err := livestore.New()
	require.NoError(tb, err)
	tb.Cleanup(live.Close)
	s, err := newCapabilityScores(live, bifrost.NewNoOpLogger())
	require.NoError(tb, err)
	s.url, s.freeURL = "http://127.0.0.1:0/models", "http://127.0.0.1:0/models/free"
	s.configure("test-key", DefaultCapabilityScoresSyncInterval)
	for key, score := range rows {
		s.rows.Put(key, score)
	}
	s.syncedAt, s.attemptedAt = time.Now(), time.Now()
	return s
}

func testScore(intelligence, coding, agentic float64) *schemas.ModelBenchmarks {
	return &schemas.ModelBenchmarks{Intelligence: &intelligence, Coding: &coding, Agentic: &agentic, Source: aaScoresSource}
}

// serveScores points both score endpoints of s at a local server.
func serveScores(t *testing.T, s *capabilityScores, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	s.url, s.freeURL = server.URL+"/models", server.URL+"/models/free"
}

// scorePage renders one page of the endpoint's payload with rows
// slug-<first>..slug-<first+count-1>, whose intelligence index is the row number.
func scorePage(first, count, page, totalPages int) string {
	rows := make([]string, 0, count)
	for i := first; i < first+count; i++ {
		rows = append(rows, fmt.Sprintf(`{"slug":"slug-%d","evaluations":{"artificial_analysis_intelligence_index":%d}}`, i, i))
	}
	return fmt.Sprintf(`{"data":[%s],"pagination":{"page":%d,"total_pages":%d,"has_more":%t}}`,
		strings.Join(rows, ","), page, totalPages, page < totalPages)
}

func TestCapabilityScoresResolvesProviderAndEffortForms(t *testing.T) {
	s := newTestScores(t, map[string]*schemas.ModelBenchmarks{
		"claude-opus-5":      testScore(54.1, 47.3, 59.1),
		"claude-opus-5-high": testScore(52.0, 45.1, 49.7),
		"grok-4-6":           testScore(50.6, 44.0, 60.4),
		"llama-3-1-70b":      testScore(30.0, 20.0, 90.0),
		"claude-sonnet-3-7":  testScore(40.0, 35.0, 70.0),
		"gpt-oss-120b":       testScore(45.0, 38.0, 20.0),
	})
	for _, tc := range []struct {
		name     string
		model    string
		alias    *string
		expectIQ float64
	}{
		{"bare id", "claude-opus-5", nil, 54.1},
		{"effort tier scored on its own", "claude-opus-5-high", nil, 52.0},
		{"unscored effort tier falls back to the base model", "claude-opus-5-xhigh", nil, 54.1},
		{"dotted revision folds to the published slug", "grok-4.6", nil, 50.6},
		{"inner org prefix and routing variant", "meta-llama/llama-3.1-70b:free", nil, 30.0},
		{"version-first Claude spelling", "claude-3.7-sonnet", nil, 40.0},
		{"alias resolves a deployment name", "my-deployment", schemas.Ptr("gpt-oss-120b"), 45.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := s.lookup(tc.model, tc.alias)
			require.NotNil(t, got, "expected a score for %q", tc.model)
			require.Equal(t, tc.expectIQ, *got.Intelligence)
			require.Equal(t, aaScoresSource, got.Source)
		})
	}
	require.Nil(t, s.lookup("some-unscored-model", nil))
}

// A listed alias stands for another provider model. When both names have
// score rows, the alias target's scores are the ones the listing reports.
func TestCapabilityScoresAliasTargetWinsOverPublicName(t *testing.T) {
	s := newTestScores(t, map[string]*schemas.ModelBenchmarks{
		"gpt-4o":      testScore(41.2, 33.0, 28.4),
		"gpt-4o-mini": testScore(20.0, 15.0, 10.0),
	})
	got := s.lookup("gpt-4o", schemas.Ptr("gpt-4o-mini"))
	require.NotNil(t, got)
	require.Equal(t, 20.0, *got.Intelligence, "an alias must report the scores of the model it routes to")
	plain := s.lookup("gpt-4o", nil)
	require.NotNil(t, plain)
	require.Equal(t, 41.2, *plain.Intelligence)
}

// The catalog attaches the scores on its single enrichment path, keyed by the
// model name without the provider, keeps benchmarks a model already carries,
// and every provider serving a model reports the same indices.
func TestEnrichListModelsResponseAttachesCapabilityScores(t *testing.T) {
	mc := catalogForTest(t, nil)
	mc.scores = newTestScores(t, map[string]*schemas.ModelBenchmarks{"gpt-4o": testScore(41.2, 33.0, 28.4)})
	preset := &schemas.ModelBenchmarks{Source: "provider"}
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "openai/gpt-4o"},
		{ID: "azure/gpt-4o"},
		{ID: "openai/gpt-4o", Benchmarks: preset},
		{ID: "openai/unscored"},
	}}
	mc.EnrichListModelsResponse(resp)
	for _, i := range []int{0, 1} {
		got := resp.Data[i].Benchmarks
		require.NotNil(t, got, resp.Data[i].ID)
		require.Equal(t, 41.2, *got.Intelligence)
		require.Equal(t, 33.0, *got.Coding)
		require.Equal(t, 28.4, *got.Agentic)
	}
	require.Same(t, preset, resp.Data[2].Benchmarks, "benchmarks the model already carries must be kept")
	require.Nil(t, resp.Data[3].Benchmarks)

	retrieved := &schemas.BifrostModelRetrieveResponse{Model: schemas.Model{ID: "openai/gpt-4o"}}
	mc.EnrichModelRetrieveResponse(retrieved)
	require.NotNil(t, retrieved.Model.Benchmarks)
	require.Equal(t, 41.2, *retrieved.Model.Benchmarks.Intelligence)
}

// The output speed the publisher reports is measured on one provider endpoint;
// copied to every provider serving the model it is wrong, so it is not read.
func TestScoreRowsFromPayloadReadsIndicesOnly(t *testing.T) {
	var payload aaModelsResponse
	require.NoError(t, json.Unmarshal([]byte(`{"data":[
		{"slug":"measured","evaluations":{"artificial_analysis_intelligence_index":50,"artificial_analysis_coding_index":41,"artificial_analysis_agentic_index":30},"performance":{"median_output_tokens_per_second":120.5},"performance_v3":{"mean_output_tokens_per_second":62}},
		{"slug":"null-indices","evaluations":{"artificial_analysis_intelligence_index":null,"artificial_analysis_coding_index":null,"artificial_analysis_agentic_index":null},"performance_v3":{"mean_output_tokens_per_second":62}},
		{"slug":"partial","evaluations":{"artificial_analysis_intelligence_index":34,"artificial_analysis_coding_index":null}}
	]}`), &payload))
	rows := scoreRowsFromPayload(&payload)
	_, ok := rows["null-indices"]
	require.False(t, ok, "a row with only null indices must publish nothing")
	got := rows["measured"]
	require.NotNil(t, got)
	require.Equal(t, 50.0, *got.Intelligence)
	require.Equal(t, 41.0, *got.Coding)
	require.Equal(t, 30.0, *got.Agentic)
	partial := rows["partial"]
	require.NotNil(t, partial)
	require.Nil(t, partial.Coding, "a null index must stay absent, not become 0")
	body, err := json.Marshal(got)
	require.NoError(t, err)
	require.NotContains(t, string(body), "per_second")
}

func TestCapabilityScoresFetchWalksPagesAndFallsBackToFreeEndpoint(t *testing.T) {
	s := newTestScores(t, nil)
	var mu sync.Mutex
	var requests []string
	serveScores(t, s, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.RequestURI())
		mu.Unlock()
		if r.Header.Get(aaScoresHeaderName) != "tier-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// The key's tier does not cover the full endpoint.
		if r.URL.Path == "/models" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		page := 1
		fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
		fmt.Fprint(w, scorePage((page-1)*200, 200, page, 3))
	})
	rows, complete, err := s.fetch(context.Background(), "tier-key")
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, rows, 600)
	require.Equal(t, []string{"/models", "/models/free", "/models/free?page=2", "/models/free?page=3"}, requests)
}

// A redirect to another host would carry x-api-key there: it is refused, and
// the other host never sees the key.
func TestCapabilityScoresFetchRefusesOffHostRedirect(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(aaScoresHeaderName) != "" {
			leaked.Store(true)
		}
		fmt.Fprint(w, scorePage(0, aaScoresMinRows, 1, 1))
	}))
	t.Cleanup(other.Close)
	otherURL := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	s := newTestScores(t, nil)
	serveScores(t, s, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherURL+"/models", http.StatusFound)
	})
	_, _, err := s.fetch(context.Background(), "secret-key")
	require.ErrorIs(t, err, errScoresRedirectOffHost)
	require.False(t, leaked.Load(), "the API key reached the redirect target")
}

func TestCapabilityScoresFetchFollowsSameHostRedirect(t *testing.T) {
	s := newTestScores(t, nil)
	serveScores(t, s, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			http.Redirect(w, r, "/moved", http.StatusMovedPermanently)
			return
		}
		require.Equal(t, "k", r.Header.Get(aaScoresHeaderName))
		fmt.Fprint(w, scorePage(0, 10, 1, 1))
	})
	rows, complete, err := s.fetch(context.Background(), "k")
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, rows, 10)
}

func TestCapabilityScoresRefreshPublishesFullPayloadAndIgnoresShortOne(t *testing.T) {
	s := newTestScores(t, map[string]*schemas.ModelBenchmarks{"claude-opus-5": testScore(54.1, 47.3, 59.1)})
	s.syncedAt, s.attemptedAt = time.Time{}, time.Time{}
	rows, totalPages, failPage := 3, 1, 0
	serveScores(t, s, func(w http.ResponseWriter, r *http.Request) {
		page := 1
		fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
		if page == failPage {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, scorePage((page-1)*rows, rows, page, totalPages))
	})
	synced := func() time.Time {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.syncedAt
	}
	s.refresh(context.Background())
	_, ok := s.rows.Get("claude-opus-5")
	require.True(t, ok, "a short payload must not remove the stored rows")
	_, ok = s.rows.Get("slug-0")
	require.False(t, ok, "rows from a short payload must not be published")
	require.True(t, synced().IsZero(), "a short payload must not count as a refresh")

	// Page 2 of 2 fails: page 1 is published, but the walk is not complete.
	rows, totalPages, failPage = aaScoresMinRows, 2, 2
	s.refresh(context.Background())
	require.NotNil(t, s.lookup("slug-63", nil))
	require.True(t, synced().IsZero(), "a partial walk must not count as a refresh")

	failPage = 0
	s.refresh(context.Background())
	got := s.lookup("slug-127", nil)
	require.NotNil(t, got, "a full walk must be published")
	require.Equal(t, 127.0, *got.Intelligence)
	require.False(t, synced().IsZero(), "a complete refresh must be recorded")
}

// due paces the sync worker: nothing without a key, a refresh once the
// interval has passed, and a retry wait after any attempt.
func TestCapabilityScoresDue(t *testing.T) {
	s := newTestScores(t, nil)
	now := time.Now()
	require.False(t, s.due(now), "just synced")
	s.syncedAt = now.Add(-DefaultCapabilityScoresSyncInterval)
	s.attemptedAt = now.Add(-capabilityScoresRetryWait)
	require.True(t, s.due(now))
	s.attemptedAt = now
	require.False(t, s.due(now), "a failed attempt waits capabilityScoresRetryWait")
	s.configure("", DefaultCapabilityScoresSyncInterval)
	require.False(t, s.due(now.Add(48*time.Hour)), "no key, no refresh")
}

// Removing the key turns the scores off and drops them; a new key refreshes.
func TestCapabilityScoresConfigure(t *testing.T) {
	s := newTestScores(t, map[string]*schemas.ModelBenchmarks{"gpt-4o": testScore(41.2, 33.0, 28.4)})
	require.NotNil(t, s.lookup("gpt-4o", nil))
	require.False(t, s.configure("test-key", time.Hour), "an unchanged key needs no refresh")
	require.False(t, s.configure("", time.Hour))
	require.Nil(t, s.lookup("gpt-4o", nil), "no key, no scores")
	_, ok := s.rows.Get("gpt-4o")
	require.False(t, ok, "removing the key must drop the stored rows")
	require.True(t, s.configure("new-key", time.Hour), "a new key starts a refresh")
}

func TestResolveCapabilityScoresConfig(t *testing.T) {
	key, interval := resolveCapabilityScoresConfig(nil)
	require.Empty(t, key)
	require.Equal(t, DefaultCapabilityScoresSyncInterval, interval)
	tooShort := int64(60)
	key, interval = resolveCapabilityScoresConfig(&Config{ArtificialAnalysisAPIKey: schemas.NewSecretVar(" aa-key "), CapabilityScoresSyncInterval: &tooShort})
	require.Equal(t, "aa-key", key)
	require.Equal(t, time.Duration(MinimumCapabilityScoresSyncIntervalSec)*time.Second, interval)
	tooLong := int64(math.MaxInt64)
	_, interval = resolveCapabilityScoresConfig(&Config{CapabilityScoresSyncInterval: &tooLong})
	require.Equal(t, time.Duration(MaximumCapabilityScoresSyncIntervalSec)*time.Second, interval)
}

func TestCapabilityScoresFetchPageBoundMarksWalkIncomplete(t *testing.T) {
	for _, tc := range []struct {
		totalPages   int
		wantComplete bool
		wantRequests int
	}{
		{totalPages: aaScoresMaxPages, wantComplete: true, wantRequests: aaScoresMaxPages},
		{totalPages: aaScoresMaxPages + 1, wantComplete: false, wantRequests: aaScoresMaxPages},
	} {
		t.Run(fmt.Sprintf("%d pages", tc.totalPages), func(t *testing.T) {
			s := newTestScores(t, nil)
			var requests atomic.Int64
			serveScores(t, s, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				page := 1
				fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
				fmt.Fprint(w, scorePage((page-1)*10, 10, page, tc.totalPages))
			})
			rows, complete, err := s.fetch(context.Background(), "k")
			require.NoError(t, err)
			require.Equal(t, tc.wantComplete, complete)
			require.EqualValues(t, tc.wantRequests, requests.Load())
			require.Len(t, rows, 10*tc.wantRequests)
		})
	}
}

func TestCapabilityScoresFetchRejectsOversizedPage(t *testing.T) {
	s := newTestScores(t, nil)
	serveScores(t, s, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"slug":"%s"}]}`, strings.Repeat("a", aaScoresMaxPageBytes))
	})
	_, _, err := s.fetch(context.Background(), "k")
	require.Error(t, err, "a page over the byte cap must be rejected")
}

// Init with a key fetches the scores on the catalog's sync worker, with no list
// call to start it; a key added through UpdateSyncConfig does the same, and
// Cleanup stops the refresh with the catalog.
func TestCatalogFetchesCapabilityScoresOnItsSyncWorker(t *testing.T) {
	var keys sync.Map
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		keys.Store(r.Header.Get(aaScoresHeaderName), true)
		rows := []string{`{"slug":"gpt-4o","evaluations":{"artificial_analysis_intelligence_index":41.2}}`}
		for i := 1; i < aaScoresMinRows; i++ {
			rows = append(rows, fmt.Sprintf(`{"slug":"filler-%d","evaluations":{"artificial_analysis_intelligence_index":1}}`, i))
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(rows, ","))
	}))
	t.Cleanup(server.Close)
	oldURL, oldFree := aaScoresURL, aaScoresFreeURL
	aaScoresURL, aaScoresFreeURL = server.URL+"/models", server.URL+"/models/free"
	t.Cleanup(func() { aaScoresURL, aaScoresFreeURL = oldURL, oldFree })

	dir := t.TempDir()
	pricingURL := "file://" + filepath.Join(dir, "pricing.json")
	paramsURL := "file://" + filepath.Join(dir, "params.json")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","input_cost_per_token":0.0000025,"output_cost_per_token":0.00001}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{}`), 0o600))
	disabled := int64(0)
	cfg := &Config{PricingURL: &pricingURL, ModelParametersURL: &paramsURL, MCPLibrarySyncInterval: &disabled}

	scored := func(mc *ModelCatalog) bool {
		resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{{ID: "openai/gpt-4o"}}}
		mc.EnrichListModelsResponse(resp)
		return resp.Data[0].Benchmarks != nil && *resp.Data[0].Benchmarks.Intelligence == 41.2
	}

	t.Run("key at boot", func(t *testing.T) {
		live, err := livestore.New()
		require.NoError(t, err)
		t.Cleanup(live.Close)
		withKey := *cfg
		withKey.ArtificialAnalysisAPIKey = schemas.NewSecretVar("boot-key")
		mc, err := Init(context.Background(), &withKey, nil, live, bifrost.NewNoOpLogger())
		require.NoError(t, err)
		t.Cleanup(func() { _ = mc.Cleanup() })
		require.Eventually(t, func() bool { return scored(mc) }, 5*time.Second, 10*time.Millisecond)
		_, ok := keys.Load("boot-key")
		require.True(t, ok)
		require.NoError(t, mc.Cleanup())
	})

	t.Run("key added at runtime", func(t *testing.T) {
		live, err := livestore.New()
		require.NoError(t, err)
		t.Cleanup(live.Close)
		mc, err := Init(context.Background(), cfg, nil, live, bifrost.NewNoOpLogger())
		require.NoError(t, err)
		t.Cleanup(func() { _ = mc.Cleanup() })
		before := requests.Load()
		require.False(t, scored(mc), "no key, no scores")
		require.Equal(t, before, requests.Load(), "no key, no request")
		withKey := *cfg
		withKey.ArtificialAnalysisAPIKey = schemas.NewSecretVar("runtime-key")
		require.NoError(t, mc.UpdateSyncConfig(context.Background(), &withKey))
		require.Eventually(t, func() bool { return scored(mc) }, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, mc.UpdateSyncConfig(context.Background(), cfg))
		require.False(t, scored(mc), "removing the key must drop the scores")
	})
}

// A memoized score lasts no longer than the row it was read from: when the row
// expires without a refresh, the listing stops reporting it.
func TestCapabilityScoresMemoEndsWithItsRow(t *testing.T) {
	s := newTestScores(t, nil)
	s.rows.PutWithTTL("gpt-4o", testScore(41.2, 33.0, 28.4), 200*time.Millisecond)
	require.NotNil(t, s.lookup("gpt-4o", nil))
	require.Eventually(t, func() bool { return s.lookup("gpt-4o", nil) == nil }, 2*time.Second, 20*time.Millisecond,
		"the memo must not report a score whose row has expired")
}

// BenchmarkEnrichCapabilityScores measures the scores' share of the list-models
// enrichment: off (no key) and on, with a 500-model listing against a scored
// catalog, after the first call has resolved every listed model.
func BenchmarkEnrichCapabilityScores(b *testing.B) {
	models := make([]schemas.Model, 500)
	for i := range models {
		models[i].ID = fmt.Sprintf("openai/slug-%d", i*2)
	}
	rows := make(map[string]*schemas.ModelBenchmarks, 700)
	for i := range 700 {
		rows[fmt.Sprintf("slug-%d", i)] = testScore(float64(i), float64(i), 10)
	}
	run := func(b *testing.B, s *capabilityScores) {
		b.ReportAllocs()
		for b.Loop() {
			for i := range models {
				_, name := schemas.ParseModelString(models[i].ID, "")
				models[i].Benchmarks = s.lookup(name, nil)
			}
		}
	}
	b.Run("off", func(b *testing.B) {
		s := newTestScores(b, nil)
		s.configure("", DefaultCapabilityScoresSyncInterval)
		run(b, s)
	})
	b.Run("on", func(b *testing.B) { run(b, newTestScores(b, rows)) })
}

// initCaches returns the first table it cannot register and builds no score index past it.
func TestInitCachesReturnsTableRegistrationFailure(t *testing.T) {
	for _, taken := range []string{maxOutputTokensTable, capabilityScoresTable, capabilityScoresResolvedTable} {
		t.Run(taken, func(t *testing.T) {
			live, err := livestore.New()
			require.NoError(t, err)
			t.Cleanup(live.Close)
			_, err = live.NewTable[string, int](context.Background(), taken)
			require.NoError(t, err)
			mc := &ModelCatalog{logger: bifrost.NewNoOpLogger()}
			err = mc.initCaches(live)
			require.Error(t, err)
			require.Contains(t, err.Error(), taken)
			require.Nil(t, mc.scores, "no score index after a failed registration")
		})
	}
}
