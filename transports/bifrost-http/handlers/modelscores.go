package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// Independent model capability scores for /v1/models.
//
// Clients that want to rank models by capability otherwise each need their
// own benchmark API key, and the publisher forbids shipping keys in
// client-side code. Holding one key in the gateway keeps it server-side,
// spends one request per refresh for every consumer instead of one per
// client against a shared daily quota, and gives every consumer reading
// /v1/models the same numbers.
//
// Enabled by the artificialAnalysisAPIKeyEnv environment variable. Unset means
// no score request leaves the gateway and the field is simply absent, never
// fabricated.

// artificialAnalysisAPIKeyEnv names the environment variable holding the
// Artificial Analysis API key that turns score enrichment on.
const artificialAnalysisAPIKeyEnv = "BIFROST_ARTIFICIAL_ANALYSIS_API_KEY"

// The publisher's rate limit is a fixed daily window scoped to the key's
// organisation, so the refresh interval is long: one refresh pass every six
// hours spends at most a handful of requests per day.
const (
	aaScoresSource     = "artificialanalysis.ai"
	aaScoresTTL        = 6 * time.Hour
	aaScoresTimeout    = 15 * time.Second
	aaScoresMinRows    = 64
	aaScoresRetryWait  = 5 * time.Minute
	aaScoresMaxPages   = 12
	aaScoresHeaderName = "x-api-key"
)

// Score endpoints. The free endpoint serves the public subset of the same
// shape and accepts any tier's key, so a key whose tier does not cover the
// full endpoint (403) still gets the headline indices and median speed.
// Variables rather than constants so tests can point them at a local server.
var (
	aaScoresURL     = "https://artificialanalysis.ai/api/v2/language/models"
	aaScoresFreeURL = "https://artificialanalysis.ai/api/v2/language/models/free"
)

type modelScore struct {
	Intelligence *float64
	Coding       *float64
	Agentic      *float64
	TokensPerSec *float64
}

type modelScoreIndex struct {
	mu         sync.RWMutex
	byKey      map[string]modelScore
	fetchedAt  time.Time
	attempted  time.Time
	refreshing bool
}

var aaScores = &modelScoreIndex{}

func artificialAnalysisAPIKey() string {
	return strings.TrimSpace(os.Getenv(artificialAnalysisAPIKeyEnv))
}

// attachModelBenchmarks fills Model.Benchmarks on every listed model that does
// not already carry them. A no-op when no score source is configured.
func attachModelBenchmarks(resp *schemas.BifrostListModelsResponse) {
	if resp == nil || artificialAnalysisAPIKey() == "" {
		return
	}
	for i := range resp.Data {
		attachModelBenchmark(&resp.Data[i])
	}
}

// attachModelBenchmark fills Model.Benchmarks on a single model when absent.
func attachModelBenchmark(model *schemas.Model) {
	if model == nil || model.Benchmarks != nil {
		return
	}
	_, modelName := schemas.ParseModelString(model.ID, "")
	model.Benchmarks = benchmarksForModel(modelName, model.Alias)
}

// benchmarksForModel resolves scores through the candidate forms of the model
// id and its alias. Effort-suffixed candidates are tried before the stripped
// base name: the publisher scores effort tiers separately and the tier is what
// a caller actually selects.
func benchmarksForModel(model string, alias *string) *schemas.ModelBenchmarks {
	apiKey := artificialAnalysisAPIKey()
	if apiKey == "" {
		return nil
	}
	aaScores.ensureFresh(apiKey)
	names := modelResolutionCandidates(model)
	if alias != nil && *alias != "" {
		names = append(names, modelResolutionCandidates(*alias)...)
	}
	seen := map[string]bool{}
	for _, cand := range names {
		key := scoreKey(cand)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if score, ok := aaScores.lookup(key); ok {
			return &schemas.ModelBenchmarks{
				Intelligence:          cloneScore(score.Intelligence),
				Coding:                cloneScore(score.Coding),
				Agentic:               cloneScore(score.Agentic),
				OutputTokensPerSecond: cloneScore(score.TokensPerSec),
				Source:                aaScoresSource,
			}
		}
	}
	return nil
}

// scoreKey folds a model id to the form the publisher keys on: lowercase, with
// dots, colons and spaces as dashes ("grok-4.6" -> "grok-4-6").
func scoreKey(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return ""
	}
	name = strings.ReplaceAll(name, ".", "-")
	name = strings.ReplaceAll(name, ":", "-")
	name = strings.ReplaceAll(name, " ", "-")
	return name
}

// benchmarkLookupMarkers are trailing suffixes (reasoning effort, routing
// variant, quantization) that a provider appends to a model id, peeled only to
// find a benchmark score row. This is a lookup heuristic, not a statement that
// the suffixed and base ids share identity, limits or pricing.
var benchmarkLookupMarkers = []string{
	"thinking", "high", "low", "medium", "minimal", "xhigh", "max",
	"free", "nitro", "exacto", "floor",
	"nvfp4", "fp8", "fp4", "bf16", "int8", "int4",
}

// stripTrailingModelMarkers peels one or more trailing lookup markers
// ("claude-opus-5-high" -> "claude-opus-5", "llama-3.3-70b:free" ->
// "llama-3.3-70b"). Returns the input unchanged when it has none.
func stripTrailingModelMarkers(model string) string {
	for {
		trimmed := strings.TrimSpace(model)
		next := trimmed
		for _, m := range benchmarkLookupMarkers {
			for _, sep := range []string{"-", ":"} {
				suffix := sep + m
				if len(trimmed) > len(suffix) && strings.EqualFold(trimmed[len(trimmed)-len(suffix):], suffix) {
					next = trimmed[:len(trimmed)-len(suffix)]
					break
				}
			}
			if next != trimmed {
				break
			}
		}
		if next == trimmed {
			return next
		}
		model = next
	}
}

// claudeVersionFirstPattern matches the version-before-family Claude spelling
// some providers use ("claude-3-7-sonnet"), which the publisher lists
// family-first ("claude-sonnet-3-7").
var claudeVersionFirstPattern = regexp.MustCompile(`^claude-([0-9](?:[0-9.\-]*[0-9])?)-(opus|sonnet|haiku)$`)

// swapClaudeVersionFamily rewrites "claude-3.7-sonnet" -> "claude-sonnet-3-7".
// Returns "" when the name is not in the version-first form.
func swapClaudeVersionFamily(model string) string {
	m := claudeVersionFirstPattern.FindStringSubmatch(strings.ToLower(model))
	if m == nil {
		return ""
	}
	return "claude-" + m[2] + "-" + strings.ReplaceAll(m[1], ".", "-")
}

// lastPathSegment returns the substring after the final "/", dropping an
// inner org or namespace prefix ("meta/llama-3.1-70b-instruct" ->
// "llama-3.1-70b-instruct").
func lastPathSegment(model string) string {
	if i := strings.LastIndex(model, "/"); i >= 0 && i+1 < len(model) {
		return model[i+1:]
	}
	return model
}

// modelResolutionCandidates lists the benchmark lookup forms of a model id,
// most specific first: as reported, marker-stripped, inner org prefix dropped,
// and the family-first Claude spelling. Used only to attach attributed
// benchmark scores.
func modelResolutionCandidates(model string) []string {
	segment := lastPathSegment(model)
	stripped := stripTrailingModelMarkers(segment)
	cands := []string{model, stripTrailingModelMarkers(model), segment, stripped}
	if swapped := swapClaudeVersionFamily(stripped); swapped != "" {
		cands = append(cands, swapped)
	}
	return cands
}

// cloneScore copies a score so a response never shares memory with the index.
func cloneScore(value *float64) *float64 {
	if value == nil {
		return nil
	}
	return new(*value)
}

func (idx *modelScoreIndex) lookup(key string) (modelScore, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	score, ok := idx.byKey[key]
	return score, ok
}

// ensureFresh refreshes in the background: a list-models request never waits
// on a third-party endpoint. The first request after boot therefore reports no
// scores, and the next one has them.
func (idx *modelScoreIndex) ensureFresh(apiKey string) {
	now := time.Now()
	idx.mu.Lock()
	stale := now.Sub(idx.fetchedAt) >= aaScoresTTL
	retryDue := now.Sub(idx.attempted) >= aaScoresRetryWait
	if !stale || idx.refreshing || !retryDue {
		idx.mu.Unlock()
		return
	}
	idx.refreshing = true
	idx.attempted = now
	idx.mu.Unlock()
	go idx.refresh(apiKey)
}

// refresh fetches the score catalog and swaps it in. A short payload is a
// stub, a truncated mirror or an intercepted transport: the previous snapshot
// is kept rather than pinning the catalog to a handful of scores for a whole
// TTL.
func (idx *modelScoreIndex) refresh(apiKey string) {
	rows, err := fetchAAScores(apiKey)
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.refreshing = false
	if err != nil || len(rows) < aaScoresMinRows {
		return
	}
	idx.byKey = rows
	idx.fetchedAt = time.Now()
}

type aaModelsResponse struct {
	Data []struct {
		Slug string `json:"slug"`
		// The publisher marks an index that was not measured with an explicit
		// null; a float64 would fold that to 0 and publish a fabricated
		// worst-possible score, so the value must stay optional.
		Evaluations map[string]*float64 `json:"evaluations"`
		// Older payloads reported speed flat; current ones nest it.
		OutputTPS   *float64 `json:"median_output_tokens_per_second"`
		Performance *struct {
			OutputTPS *float64 `json:"median_output_tokens_per_second"`
		} `json:"performance"`
	} `json:"data"`
	// The endpoints paginate at 200 rows.
	Pagination *aaPagination `json:"pagination"`
}

type aaPagination struct {
	Page       int  `json:"page"`
	TotalPages int  `json:"total_pages"`
	HasMore    bool `json:"has_more"`
}

func fetchAAScores(apiKey string) (map[string]modelScore, error) {
	baseURL := aaScoresURL
	payload, err := fetchAAPayload(apiKey, baseURL, 1)
	// 403 means the key is valid but its tier does not cover this endpoint;
	// the free endpoint serves the public subset of the same shape.
	if scoreErr, ok := err.(*scoreFetchError); ok && scoreErr.status == http.StatusForbidden {
		baseURL = aaScoresFreeURL
		payload, err = fetchAAPayload(apiKey, baseURL, 1)
	}
	if err != nil {
		return nil, err
	}
	rows := scoreRowsFromPayload(payload)
	// aaScoresMaxPages bounds the walk so a publisher-side pagination bug
	// cannot spin the refresh.
	for page := 2; page <= aaScoresMaxPages && morePages(payload, page); page++ {
		next, err := fetchAAPayload(apiKey, baseURL, page)
		if err != nil {
			// Keep the pages already collected: a partial catalog still beats
			// none, and the row floor rejects a truncated first page.
			break
		}
		for key, score := range scoreRowsFromPayload(next) {
			if _, seen := rows[key]; !seen {
				rows[key] = score
			}
		}
		payload = next
	}
	return rows, nil
}

func morePages(payload *aaModelsResponse, next int) bool {
	if payload == nil || payload.Pagination == nil {
		return false
	}
	if payload.Pagination.TotalPages > 0 {
		return next <= payload.Pagination.TotalPages
	}
	return payload.Pagination.HasMore
}

func fetchAAPayload(apiKey, url string, page int) (*aaModelsResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), aaScoresTimeout)
	defer cancel()
	if page > 1 {
		url = fmt.Sprintf("%s?page=%d", url, page)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(aaScoresHeaderName, apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &scoreFetchError{status: resp.StatusCode}
	}
	var payload aaModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

func scoreRowsFromPayload(payload *aaModelsResponse) map[string]modelScore {
	if payload == nil {
		return nil
	}
	rows := make(map[string]modelScore, len(payload.Data))
	for _, entry := range payload.Data {
		key := scoreKey(entry.Slug)
		if key == "" {
			continue
		}
		score := modelScore{
			Intelligence: entry.Evaluations["artificial_analysis_intelligence_index"],
			Coding:       entry.Evaluations["artificial_analysis_coding_index"],
			// Agentic scoring is the closest published proxy for tool-driven
			// work, so it is exposed alongside rather than chosen for the
			// consumer.
			Agentic: entry.Evaluations["artificial_analysis_agentic_index"],
		}
		// Unmeasured speed is published as 0 rather than omitted.
		speed := entry.OutputTPS
		if speed == nil && entry.Performance != nil {
			speed = entry.Performance.OutputTPS
		}
		if speed != nil && *speed > 0 {
			score.TokensPerSec = speed
		}
		if score.Intelligence == nil && score.Coding == nil && score.Agentic == nil && score.TokensPerSec == nil {
			continue
		}
		rows[key] = score
	}
	return rows
}

type scoreFetchError struct {
	status int
}

func (e *scoreFetchError) Error() string {
	return "model score fetch failed with status " + http.StatusText(e.status)
}
