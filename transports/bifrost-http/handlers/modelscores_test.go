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
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// newTestScoreIndex builds an enabled score index over a fresh live store,
// seeded with rows and marked fresh so no refresh starts on its own.
func newTestScoreIndex(tb testing.TB, rows map[string]modelScore) *modelScoreIndex {
	tb.Helper()
	if logger == nil {
		SetLogger(&mockLogger{})
	}
	live, err := livestore.New()
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(live.Close)
	tb.Setenv(artificialAnalysisAPIKeyEnv, "test-key")
	idx, err := newModelScoreIndex(live)
	if err != nil || idx == nil {
		tb.Fatalf("expected an enabled index, got %v, %v", idx, err)
	}
	// Point the endpoints at an address that refuses connections, so a test
	// that forgets serveScores can never reach the network.
	idx.url, idx.freeURL = "http://127.0.0.1:0/models", "http://127.0.0.1:0/models/free"
	for key, score := range rows {
		idx.scores.Put(key, score)
	}
	idx.fetchedAt, idx.attempted = time.Now(), time.Now()
	return idx
}

func testScore(intelligence, coding, tps float64) modelScore {
	return modelScore{Intelligence: &intelligence, Coding: &coding, TokensPerSec: &tps}
}

// serveScores points both score endpoints of idx at a local server.
func serveScores(t *testing.T, idx *modelScoreIndex, handler http.HandlerFunc) {
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	idx.url, idx.freeURL = server.URL+"/models", server.URL+"/models/free"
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

func TestModelScoreIndex_ResolvesProviderAndEffortForms(t *testing.T) {
	idx := newTestScoreIndex(t, map[string]modelScore{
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
			got := idx.benchmarksFor(tc.model, tc.alias)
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

	if got := idx.benchmarksFor("some-unscored-model", nil); got != nil {
		t.Fatalf("an unscored model must report no benchmarks, got %#v", got)
	}
}

func TestModelScoreIndex_DisabledWithoutKey(t *testing.T) {
	live, err := livestore.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(live.Close)
	t.Setenv(artificialAnalysisAPIKeyEnv, " ")

	h := NewInferenceHandler(nil, nil, &lib.Config{LiveStore: live})
	if h.scores != nil {
		t.Fatalf("no score index may exist without a key")
	}
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{{ID: "anthropic/claude-opus-5"}}}
	h.scores.attachList(resp)
	retrieved := schemas.Model{ID: "claude-opus-5"}
	h.scores.attach(&retrieved)
	if resp.Data[0].Benchmarks != nil || retrieved.Benchmarks != nil {
		t.Fatalf("no score source may be consulted without a key")
	}

	t.Setenv(artificialAnalysisAPIKeyEnv, "test-key")
	if h := NewInferenceHandler(nil, nil, &lib.Config{LiveStore: live}); h.scores == nil {
		t.Fatalf("the key must turn the score index on")
	}
}

func TestModelScoreIndex_FillsListAndKeepsExisting(t *testing.T) {
	idx := newTestScoreIndex(t, map[string]modelScore{"gpt-4o": testScore(41.2, 33.0, 120.5)})
	preset := &schemas.ModelBenchmarks{Source: "provider"}
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "openai/gpt-4o"},
		{ID: "azure/gpt-4o", Benchmarks: preset},
	}}

	idx.attachList(resp)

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
	if again := idx.benchmarksFor("gpt-4o", nil); again == nil || *again.Intelligence != 41.2 {
		t.Fatalf("mutating a response must not change the index, got %#v", again)
	}
}

func TestModelScoreIndexFetch_WalksPagesAndFallsBackToFreeEndpoint(t *testing.T) {
	var requests []string
	idx := newTestScoreIndex(t, nil)
	idx.apiKey = "tier-key"
	serveScores(t, idx, func(w http.ResponseWriter, r *http.Request) {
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

	rows, complete, err := idx.fetch()
	if err != nil || !complete {
		t.Fatalf("fetch must complete through the free endpoint: complete=%v err=%v", complete, err)
	}
	if len(rows) != 600 {
		t.Fatalf("every page must be collected, got %d rows", len(rows))
	}
	want := []string{"/models", "/models/free", "/models/free?page=2", "/models/free?page=3"}
	if strings.Join(requests, " ") != strings.Join(want, " ") {
		t.Fatalf("expected requests %v, got %v", want, requests)
	}
}

func TestModelScoreIndexRefresh_PublishesFullPayloadAndIgnoresShortOne(t *testing.T) {
	idx := newTestScoreIndex(t, map[string]modelScore{"claude-opus-5": testScore(54.1, 47.3, 59.1)})
	idx.fetchedAt = time.Time{}
	rows, totalPages, failPage := 3, 1, 0
	serveScores(t, idx, func(w http.ResponseWriter, r *http.Request) {
		page := 1
		fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
		if page == failPage {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, scorePage((page-1)*rows, rows, page, totalPages))
	})
	recorded := func() time.Time {
		idx.mu.Lock()
		defer idx.mu.Unlock()
		if idx.refreshing {
			t.Fatalf("refresh must clear the refreshing flag")
		}
		return idx.fetchedAt
	}

	idx.refresh()
	if _, ok := idx.scores.Get("claude-opus-5"); !ok {
		t.Fatalf("a short payload must not remove the stored rows")
	}
	if _, ok := idx.scores.Get("slug-0"); ok {
		t.Fatalf("rows from a short payload must not be published")
	}
	if !recorded().IsZero() {
		t.Fatalf("a short payload must not count as a refresh")
	}

	// Page 2 of 2 fails: page 1 is published, but the walk is not fresh.
	rows, totalPages, failPage = aaScoresMinRows, 2, 2
	idx.refresh()
	if got := idx.benchmarksFor("slug-63", nil); got == nil || got.Intelligence == nil || *got.Intelligence != 63 {
		t.Fatalf("the pages read before a failure must be published, got %#v", got)
	}
	if !recorded().IsZero() {
		t.Fatalf("a partial walk must not count as a refresh")
	}

	failPage = 0
	idx.refresh()
	if got := idx.benchmarksFor("slug-127", nil); got == nil || got.Intelligence == nil || *got.Intelligence != 127 {
		t.Fatalf("a full walk must be published, got %#v", got)
	}
	if _, ok := idx.scores.Get("claude-opus-5"); !ok {
		t.Fatalf("rows missing from a refresh stay until their expiry")
	}
	if recorded().IsZero() {
		t.Fatalf("a complete refresh must be recorded")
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
		{"slug":"null-index-with-speed","evaluations":{"artificial_analysis_intelligence_index":null,"artificial_analysis_coding_index":null},"performance":{"median_output_tokens_per_second":39.37}},
		{"slug":"v3-only","evaluations":{"artificial_analysis_intelligence_index":32},"performance":{"median_output_tokens_per_second":null},"performance_v3":{"mean_output_tokens_per_second":62}},
		{"slug":"v3-preferred","evaluations":{"artificial_analysis_intelligence_index":33},"performance":{"median_output_tokens_per_second":80},"performance_v3":{"mean_output_tokens_per_second":62}},
		{"slug":"v3-unmeasured","evaluations":{"artificial_analysis_intelligence_index":34},"performance":{"median_output_tokens_per_second":80},"performance_v3":null}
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
	if got := rows["v3-only"]; got.TokensPerSec == nil || *got.TokensPerSec != 62 {
		t.Fatalf("performance_v3 speed must be read once the median is null, got %#v", got.TokensPerSec)
	}
	if got := rows["v3-preferred"]; got.TokensPerSec == nil || *got.TokensPerSec != 62 {
		t.Fatalf("performance_v3 speed must win over the older median, got %#v", got.TokensPerSec)
	}
	if got := rows["v3-unmeasured"]; got.TokensPerSec == nil || *got.TokensPerSec != 80 {
		t.Fatalf("the older median must still be read when performance_v3 is null, got %#v", got.TokensPerSec)
	}
}

func TestModelScoreIndexFetch_PageBoundMarksWalkIncomplete(t *testing.T) {
	for _, tc := range []struct {
		totalPages   int
		wantComplete bool
		wantRequests int
	}{
		{totalPages: aaScoresMaxPages, wantComplete: true, wantRequests: aaScoresMaxPages},
		{totalPages: aaScoresMaxPages + 1, wantComplete: false, wantRequests: aaScoresMaxPages},
	} {
		t.Run(fmt.Sprintf("%d pages", tc.totalPages), func(t *testing.T) {
			idx := newTestScoreIndex(t, nil)
			requests := 0
			serveScores(t, idx, func(w http.ResponseWriter, r *http.Request) {
				requests++
				page := 1
				fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
				fmt.Fprint(w, scorePage((page-1)*10, 10, page, tc.totalPages))
			})
			rows, complete, err := idx.fetch()
			if err != nil {
				t.Fatalf("fetch failed: %v", err)
			}
			if complete != tc.wantComplete || requests != tc.wantRequests {
				t.Fatalf("complete=%v requests=%d, want complete=%v requests=%d", complete, requests, tc.wantComplete, tc.wantRequests)
			}
			if len(rows) != 10*tc.wantRequests {
				t.Fatalf("got %d rows, want %d", len(rows), 10*tc.wantRequests)
			}
		})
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

// BenchmarkModelScoreIndexAttachList measures the list-models cost: off (no
// key, a nil index) and on with a 500-model listing against a scored catalog.
func BenchmarkModelScoreIndexAttachList(b *testing.B) {
	models := make([]schemas.Model, 500)
	for i := range models {
		models[i].ID = fmt.Sprintf("openai/slug-%d", i*2)
	}
	resp := &schemas.BifrostListModelsResponse{Data: models}

	b.Run("off", func(b *testing.B) {
		var idx *modelScoreIndex
		b.ReportAllocs()
		for b.Loop() {
			idx.attachList(resp)
		}
	})
	b.Run("on", func(b *testing.B) {
		rows := make(map[string]modelScore, 700)
		for i := range 700 {
			rows[fmt.Sprintf("slug-%d", i)] = testScore(float64(i), float64(i), 10)
		}
		idx := newTestScoreIndex(b, rows)
		b.ReportAllocs()
		for b.Loop() {
			for i := range resp.Data {
				resp.Data[i].Benchmarks = nil
			}
			idx.attachList(resp)
		}
	})
}

func TestModelScoreIndex_ListAndRetrieveRoutesCarryScores(t *testing.T) {
	key := scribeProviderKey()
	key.Aliases = nil
	vk := scribeVirtualKey("capability-scores", schemas.WhiteList{"*"}, nil, true)
	handler, _, _ := newElevenlabsScribeHandler(t, []schemas.Key{key}, []configtables.TableVirtualKey{vk})
	handler.scores = newTestScoreIndex(t, map[string]modelScore{
		"eleven-turbo-v2-5": testScore(20, 10, 300),
		"gpt-4o-mini":       testScore(35, 30, 80),
	})

	listModels := func() schemas.BifrostListModelsResponse {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/v1/models?provider=elevenlabs")
		ctx.Request.Header.Set("x-bf-vk", vk.Value.GetValue())
		handler.listModels(ctx)
		require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var response schemas.BifrostListModelsResponse
		require.NoError(t, schemas.Unmarshal(ctx.Response.Body(), &response))
		require.Len(t, response.Data, 1)
		return response
	}

	listed := listModels().Data[0].Benchmarks
	require.NotNil(t, listed, "GET /v1/models must carry scores")
	require.Equal(t, 20.0, *listed.Intelligence)
	require.Equal(t, 300.0, *listed.OutputTokensPerSecond)
	require.Equal(t, aaScoresSource, listed.Source)

	retrieve := &fasthttp.RequestCtx{}
	retrieve.Request.SetRequestURI("/v1/models/openai/gpt-4o-mini")
	retrieve.SetUserValue("model", "openai/gpt-4o-mini")
	retrieve.Request.Header.Set("x-bf-vk", vk.Value.GetValue())
	handler.modelRetrieve(retrieve)
	require.Equal(t, 200, retrieve.Response.StatusCode(), string(retrieve.Response.Body()))
	var retrieved schemas.BifrostModelRetrieveResponse
	require.NoError(t, schemas.Unmarshal(retrieve.Response.Body(), &retrieved))
	require.NotNil(t, retrieved.Benchmarks, "GET /v1/models/{model} must carry scores")
	require.Equal(t, 35.0, *retrieved.Benchmarks.Intelligence)

	handler.scores = nil
	require.Nil(t, listModels().Data[0].Benchmarks, "without a key the field must be absent")
}

func TestModelScoreIndexFetch_RejectsOversizedPage(t *testing.T) {
	idx := newTestScoreIndex(t, nil)
	serveScores(t, idx, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"slug":"%s"}]}`, strings.Repeat("a", aaScoresMaxPageBytes))
	})
	if _, _, err := idx.fetch(); err == nil {
		t.Fatalf("a page over %d bytes must be rejected", aaScoresMaxPageBytes)
	}
}

// warnCaptureLogger records Warn lines so a test can read what an operator sees.
type warnCaptureLogger struct {
	mockLogger
	warns []string
}

func (l *warnCaptureLogger) Warn(format string, args ...any) {
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
}

// TestModelScoreIndexRefresh_LogsWhyAWalkIsPartial pins the warning a partial
// walk leaves: the page bound and a failed later page are told apart, the
// failed page's status is reported, and the API key never appears.
func TestModelScoreIndexRefresh_LogsWhyAWalkIsPartial(t *testing.T) {
	for _, tc := range []struct {
		name       string
		totalPages int
		failPage   int
		want       string
	}{
		{name: "page bound", totalPages: aaScoresMaxPages + 1, want: fmt.Sprintf("stopped at the %d-page bound with more pages listed", aaScoresMaxPages)},
		{name: "later page failed", totalPages: 3, failPage: 2, want: "page 2 failed (" + (&scoreFetchError{status: http.StatusTooManyRequests}).Error() + ")"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := newTestScoreIndex(t, nil)
			capture := &warnCaptureLogger{}
			SetLogger(capture)
			t.Cleanup(func() { SetLogger(&mockLogger{}) })
			serveScores(t, idx, func(w http.ResponseWriter, r *http.Request) {
				page := 1
				fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
				if page == tc.failPage {
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				fmt.Fprint(w, scorePage((page-1)*aaScoresMinRows, aaScoresMinRows, page, tc.totalPages))
			})
			idx.refresh()
			warns := strings.Join(capture.warns, "\n")
			if !strings.Contains(warns, tc.want) {
				t.Fatalf("warnings %q do not report %q", warns, tc.want)
			}
			if strings.Contains(warns, "test-key") {
				t.Fatalf("a warning carries the API key: %q", warns)
			}
		})
	}
}
