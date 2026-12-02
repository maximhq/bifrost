package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

func seedScores(t *testing.T, rows map[string]modelScore) {
	t.Setenv(artificialAnalysisAPIKeyEnv, "test-key")
	aaScores.mu.Lock()
	aaScores.byKey = rows
	aaScores.fetchedAt = time.Now()
	aaScores.attempted = time.Now()
	aaScores.mu.Unlock()
	t.Cleanup(func() {
		aaScores.mu.Lock()
		aaScores.byKey = nil
		aaScores.fetchedAt = time.Time{}
		aaScores.attempted = time.Time{}
		aaScores.mu.Unlock()
	})
}

func testScore(intelligence, coding, tps float64) modelScore {
	return modelScore{Intelligence: &intelligence, Coding: &coding, TokensPerSec: &tps}
}

// serveScores points both score endpoints at a local server for the test.
func serveScores(t *testing.T, handler http.HandlerFunc) {
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	prevURL, prevFree := aaScoresURL, aaScoresFreeURL
	aaScoresURL, aaScoresFreeURL = server.URL+"/models", server.URL+"/models/free"
	t.Cleanup(func() { aaScoresURL, aaScoresFreeURL = prevURL, prevFree })
}

// scorePage renders one page of the endpoint's payload with rows
// slug-<first>..slug-<first+count-1>.
func scorePage(first, count, page, totalPages int) string {
	rows := make([]string, 0, count)
	for i := first; i < first+count; i++ {
		rows = append(rows, fmt.Sprintf(`{"slug":"slug-%d","evaluations":{"artificial_analysis_intelligence_index":%d},"performance":{"median_output_tokens_per_second":10}}`, i, i))
	}
	return fmt.Sprintf(`{"data":[%s],"pagination":{"page":%d,"total_pages":%d,"has_more":%t}}`,
		strings.Join(rows, ","), page, totalPages, page < totalPages)
}

func TestBenchmarksForModel_ResolvesProviderAndEffortForms(t *testing.T) {
	seedScores(t, map[string]modelScore{
		"claude-opus-5":      testScore(54.1, 47.3, 59.1),
		"claude-opus-5-high": testScore(52.0, 45.1, 49.7),
		"grok-4-6":           testScore(50.6, 44.0, 60.4),
		"llama-3-1-70b":      testScore(30.0, 20.0, 90.0),
		"claude-sonnet-3-7":  testScore(40.0, 35.0, 70.0),
		"gpt-oss-120b":       testScore(45.0, 38.0, 200.0),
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
			got := benchmarksForModel(tc.model, tc.alias)
			if got == nil || got.Intelligence == nil {
				t.Fatalf("expected a score for %q, got %#v", tc.model, got)
			}
			if *got.Intelligence != tc.expectIQ {
				t.Fatalf("expected intelligence %v for %q, got %v", tc.expectIQ, tc.model, *got.Intelligence)
			}
			if got.Source != aaScoresSource {
				t.Fatalf("scores must carry attribution, got %q", got.Source)
			}
		})
	}

	if got := benchmarksForModel("some-unscored-model", nil); got != nil {
		t.Fatalf("an unscored model must report no benchmarks, got %#v", got)
	}
}

func TestBenchmarksForModel_DisabledWithoutKey(t *testing.T) {
	seedScores(t, map[string]modelScore{"claude-opus-5": testScore(54.1, 47.3, 59.1)})
	t.Setenv(artificialAnalysisAPIKeyEnv, "")
	// Make the snapshot stale so an enabled index would start a refresh.
	aaScores.mu.Lock()
	aaScores.fetchedAt, aaScores.attempted = time.Time{}, time.Time{}
	aaScores.mu.Unlock()

	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{{ID: "anthropic/claude-opus-5"}}}
	attachModelBenchmarks(resp)
	retrieved := schemas.Model{ID: "claude-opus-5"}
	attachModelBenchmark(&retrieved)
	if got := resp.Data[0].Benchmarks; got != nil {
		t.Fatalf("no score source may be consulted without a key, got %#v", got)
	}
	if retrieved.Benchmarks != nil {
		t.Fatalf("no score source may be consulted without a key, got %#v", retrieved.Benchmarks)
	}
	aaScores.mu.RLock()
	attempted, refreshing := aaScores.attempted, aaScores.refreshing
	aaScores.mu.RUnlock()
	if !attempted.IsZero() || refreshing {
		t.Fatalf("no score request may be started without a key")
	}
}

func TestAttachModelBenchmarks_FillsListAndKeepsExisting(t *testing.T) {
	seedScores(t, map[string]modelScore{"gpt-4o": testScore(41.2, 33.0, 120.5)})
	preset := &schemas.ModelBenchmarks{Source: "provider"}
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "openai/gpt-4o"},
		{ID: "azure/gpt-4o", Benchmarks: preset},
	}}

	attachModelBenchmarks(resp)

	got := resp.Data[0].Benchmarks
	if got == nil || got.Intelligence == nil || *got.Intelligence != 41.2 {
		t.Fatalf("expected enriched benchmarks, got %#v", got)
	}
	if got.Coding == nil || *got.Coding != 33.0 {
		t.Fatalf("expected the coding index to be exposed alongside, got %#v", got.Coding)
	}
	if got.OutputTokensPerSecond == nil || *got.OutputTokensPerSecond != 120.5 {
		t.Fatalf("expected output speed to be exposed, got %#v", got.OutputTokensPerSecond)
	}
	if resp.Data[1].Benchmarks != preset {
		t.Fatalf("benchmarks already on the model must be kept, got %#v", resp.Data[1].Benchmarks)
	}

	// The response must not share memory with the index.
	*got.Intelligence = 0
	if again := benchmarksForModel("gpt-4o", nil); again == nil || *again.Intelligence != 41.2 {
		t.Fatalf("mutating a response must not change the index, got %#v", again)
	}
}

func TestScoreRowsFromPayload_ParsesEndpointShape(t *testing.T) {
	// Endpoint shape: speed nested under "performance", "not measured"
	// published as 0 or null, agentic index present.
	var payload aaModelsResponse
	if err := json.Unmarshal([]byte(`{"data":[
		{"slug":"unmeasured","evaluations":{"artificial_analysis_intelligence_index":47,"artificial_analysis_agentic_index":30},"performance":{"median_output_tokens_per_second":0}},
		{"slug":"measured","evaluations":{"artificial_analysis_intelligence_index":50,"artificial_analysis_coding_index":41},"performance":{"median_output_tokens_per_second":120.5}},
		{"slug":"legacy-flat","evaluations":{"artificial_analysis_intelligence_index":51},"median_output_tokens_per_second":61.01},
		{"slug":"null-indices","evaluations":{"artificial_analysis_intelligence_index":null,"artificial_analysis_coding_index":null,"artificial_analysis_agentic_index":null},"performance":{"median_output_tokens_per_second":null}},
		{"slug":"null-index-with-speed","evaluations":{"artificial_analysis_intelligence_index":null,"artificial_analysis_coding_index":null},"performance":{"median_output_tokens_per_second":39.37}}
	]}`), &payload); err != nil {
		t.Fatalf("payload must parse: %v", err)
	}

	rows := scoreRowsFromPayload(&payload)
	if _, ok := rows["null-indices"]; ok {
		t.Fatalf("a row with only null indices and null speed must publish nothing, got %#v", rows["null-indices"])
	}
	if got := rows["null-index-with-speed"]; got.Intelligence != nil || got.Coding != nil {
		t.Fatalf("a null index must stay absent, not become 0: %#v %#v", got.Intelligence, got.Coding)
	} else if got.TokensPerSec == nil || *got.TokensPerSec != 39.37 {
		t.Fatalf("measured speed must still publish beside null indices, got %#v", got.TokensPerSec)
	}
	if got := rows["unmeasured"]; got.TokensPerSec != nil {
		t.Fatalf("zero speed must be dropped, got %v", *got.TokensPerSec)
	}
	if got := rows["unmeasured"]; got.Agentic == nil || *got.Agentic != 30 {
		t.Fatalf("agentic index must be read, got %#v", got.Agentic)
	}
	if got := rows["measured"]; got.TokensPerSec == nil || *got.TokensPerSec != 120.5 {
		t.Fatalf("nested speed must be read, got %#v", got.TokensPerSec)
	}
	if got := rows["measured"]; got.Coding == nil || *got.Coding != 41 {
		t.Fatalf("coding index must be read, got %#v", got.Coding)
	}
	if got := rows["legacy-flat"]; got.TokensPerSec == nil || *got.TokensPerSec != 61.01 {
		t.Fatalf("flat speed must still be read, got %#v", got.TokensPerSec)
	}
}

func TestFetchAAScores_WalksPagesAndFallsBackToFreeEndpoint(t *testing.T) {
	var requests []string
	serveScores(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.RequestURI())
		if r.Header.Get(aaScoresHeaderName) != "tier-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/models" {
			// The key's tier does not cover the full endpoint.
			w.WriteHeader(http.StatusForbidden)
			return
		}
		page := 1
		fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
		fmt.Fprint(w, scorePage((page-1)*200, 200, page, 3))
	})

	rows, err := fetchAAScores("tier-key")
	if err != nil {
		t.Fatalf("fetch must succeed through the free endpoint: %v", err)
	}
	if len(rows) != 600 {
		t.Fatalf("every page must be collected, got %d rows", len(rows))
	}
	want := []string{"/models", "/models/free", "/models/free?page=2", "/models/free?page=3"}
	if strings.Join(requests, " ") != strings.Join(want, " ") {
		t.Fatalf("expected requests %v, got %v", want, requests)
	}
}

func TestModelScoreIndexRefresh_KeepsSnapshotOnShortPayload(t *testing.T) {
	seedScores(t, map[string]modelScore{"claude-opus-5": testScore(54.1, 47.3, 59.1)})
	serveScores(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, scorePage(0, 3, 1, 1))
	})

	aaScores.refresh("test-key")

	if _, ok := aaScores.lookup("claude-opus-5"); !ok {
		t.Fatalf("a short payload must not replace the previous snapshot")
	}
	if _, ok := aaScores.lookup("slug-0"); ok {
		t.Fatalf("rows from a short payload must not be published")
	}
}

func TestMorePages_WalksEveryPageThenStops(t *testing.T) {
	payload := &aaModelsResponse{Pagination: &aaPagination{Page: 1, TotalPages: 4, HasMore: true}}

	// The endpoints page at 200 rows: stopping at page 1 silently drops most
	// of the scored catalog.
	for page := 2; page <= 4; page++ {
		if !morePages(payload, page) {
			t.Fatalf("page %d must be fetched", page)
		}
	}
	if morePages(payload, 5) {
		t.Fatalf("must not walk past total_pages")
	}
	if morePages(&aaModelsResponse{}, 2) {
		t.Fatalf("an unpaginated payload must not request a second page")
	}
}
