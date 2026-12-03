package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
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
// Enabled by the artificialAnalysisAPIKeyEnv environment variable, read when
// the inference handler is built. Unset means no score index exists, no score
// request leaves the gateway and the field is simply absent, never fabricated.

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
	// aaScoresRowTTL is how long a score row outlives the refresh that wrote
	// it. Every successful refresh rewrites the rows it received, so a row
	// expires only when the publisher drops the model or refreshes keep
	// failing for a day.
	aaScoresRowTTL = 4 * aaScoresTTL
	// modelScoresTable is the live-store table the score rows live in.
	modelScoresTable = "model_capability_scores"
)

// aaScoresMaxPageBytes caps one decoded page of the score endpoint.
const aaScoresMaxPageBytes = 8 << 20

// Score endpoints. The free endpoint serves the public subset of the same
// shape and accepts any tier's key, so a key whose tier does not cover the
// full endpoint (403) still gets the headline indices and median speed.
const (
	aaScoresURL     = "https://artificialanalysis.ai/api/v2/language/models"
	aaScoresFreeURL = "https://artificialanalysis.ai/api/v2/language/models/free"
)

// modelScore is one score row. Values are never changed after they are stored.
type modelScore struct {
	Intelligence *float64
	Coding       *float64
	Agentic      *float64
	TokensPerSec *float64
}

// modelScoreIndex holds the score rows, keyed by the publisher's folded slug,
// in a live-store table, and refreshes them in the background. A nil index
// means the feature is off.
type modelScoreIndex struct {
	apiKey  string
	url     string
	freeURL string
	client  *http.Client
	scores  *livestore.Table[string, modelScore]
	mu      sync.Mutex

	// fetchedAt, attempted and refreshing schedule the background refresh.
	fetchedAt  time.Time
	attempted  time.Time
	refreshing bool
}

// newModelScoreIndex returns the score index when the API key is set, and nil
// without it.
func newModelScoreIndex(live *livestore.Store) (*modelScoreIndex, error) {
	apiKey := strings.TrimSpace(os.Getenv(artificialAnalysisAPIKeyEnv))
	if apiKey == "" {
		return nil, nil
	}
	if live == nil {
		return nil, fmt.Errorf("model capability scores: %w", livestore.ErrNoLiveStore)
	}
	scores, err := live.NewTable[string, modelScore](context.Background(), modelScoresTable, livestore.WithTTL(aaScoresRowTTL))
	if err != nil {
		return nil, err
	}
	// The API purpose client follows the gateway's global proxy.
	return &modelScoreIndex{
		apiKey:  apiKey,
		url:     aaScoresURL,
		freeURL: aaScoresFreeURL,
		client:  &http.Client{Transport: network.DefaultTransport(network.ClientPurposeAPI)},
		scores:  scores,
	}, nil
}

// attachList fills Model.Benchmarks on every listed model that does not
// already carry them. A no-op on a nil index.
func (idx *modelScoreIndex) attachList(resp *schemas.BifrostListModelsResponse) {
	if idx == nil || resp == nil {
		return
	}
	idx.ensureFresh()
	for i := range resp.Data {
		idx.attachModel(&resp.Data[i])
	}
}

// attach fills Model.Benchmarks on a single model when absent. A no-op on a
// nil index.
func (idx *modelScoreIndex) attach(model *schemas.Model) {
	if idx == nil || model == nil {
		return
	}
	idx.ensureFresh()
	idx.attachModel(model)
}

func (idx *modelScoreIndex) attachModel(model *schemas.Model) {
	if model.Benchmarks != nil {
		return
	}
	_, modelName := schemas.ParseModelString(model.ID, "")
	model.Benchmarks = idx.benchmarksFor(modelName, model.Alias)
}

// benchmarksFor resolves scores through the candidate forms of the model id
// and its alias. Effort-suffixed candidates are tried before the stripped base
// name: the publisher scores effort tiers separately and the tier is what a
// caller actually selects.
func (idx *modelScoreIndex) benchmarksFor(model string, alias *string) *schemas.ModelBenchmarks {
	var buf [2 * maxResolutionCandidates]string
	names := appendResolutionCandidates(buf[:0], model)
	if alias != nil && *alias != "" {
		names = appendResolutionCandidates(names, *alias)
	}
	for i, cand := range names {
		key := scoreKey(cand)
		if key == "" || slices.Contains(names[:i], cand) {
			continue
		}
		if score, ok := idx.scores.Get(key); ok {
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
// dots, colons, underscores and spaces as dashes ("grok-4.6" -> "grok-4-6").
func scoreKey(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return ""
	}
	name = strings.ReplaceAll(name, ".", "-")
	name = strings.ReplaceAll(name, ":", "-")
	name = strings.ReplaceAll(name, " ", "-")
	name = strings.ReplaceAll(name, "_", "-")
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

// maxResolutionCandidates is how many forms appendResolutionCandidates adds.
const maxResolutionCandidates = 5

// appendResolutionCandidates appends the benchmark lookup forms of a model id
// to dst, most specific first: as reported, marker-stripped, inner org prefix
// dropped, and the family-first Claude spelling. Used only to attach
// attributed benchmark scores.
func appendResolutionCandidates(dst []string, model string) []string {
	segment := lastPathSegment(model)
	stripped := stripTrailingModelMarkers(segment)
	dst = append(dst, model, stripTrailingModelMarkers(model), segment, stripped)
	if swapped := swapClaudeVersionFamily(stripped); swapped != "" {
		dst = append(dst, swapped)
	}
	return dst
}

// cloneScore copies a score so a response never shares memory with the index.
func cloneScore(value *float64) *float64 {
	if value == nil {
		return nil
	}
	return new(*value)
}

// ensureFresh refreshes in the background: a list-models request never waits
// on a third-party endpoint. The first request after boot therefore reports no
// scores, and the next one has them.
func (idx *modelScoreIndex) ensureFresh() {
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
	go idx.refresh()
}

// refresh fetches the score catalog and writes it to the table. A short
// payload is a stub, a truncated mirror or an intercepted transport: it is
// discarded and the rows already stored stay in place. A partial walk (a
// later page failed, or the page bound cut it short) publishes what it read
// but does not count as fresh, so the next list-models request after
// aaScoresRetryWait tries again. ensureFresh starts at most one refresh per
// aaScoresRetryWait, which also bounds the warnings below and in fetch.
func (idx *modelScoreIndex) refresh() {
	rows, complete, err := idx.fetch()
	switch {
	case err != nil:
		logger.Warn("model capability scores: refresh failed, keeping stored scores: %v", err)
	case len(rows) < aaScoresMinRows:
		logger.Warn("model capability scores: refresh returned %d scored models (fewer than %d), keeping stored scores", len(rows), aaScoresMinRows)
	default:
		for key, score := range rows {
			idx.scores.Put(key, score)
		}
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.refreshing = false
	if err == nil && complete && len(rows) >= aaScoresMinRows {
		idx.fetchedAt = time.Now()
	}
}

type aaModelsResponse struct {
	Data []struct {
		Slug string `json:"slug"`
		// The publisher marks an index that was not measured with an explicit
		// null; a float64 would fold that to 0 and publish a fabricated
		// worst-possible score, so the value must stay optional.
		Evaluations map[string]*float64 `json:"evaluations"`
		// Performance v3 publishes the mean output speed; the older median
		// fields return null from December 10, 2026 and are read only as a
		// fallback. The oldest payloads reported the median flat.
		OutputTPS     *float64             `json:"median_output_tokens_per_second"`
		Performance   *aaMedianPerformance `json:"performance"`
		PerformanceV3 *aaPerformanceV3     `json:"performance_v3"`
	} `json:"data"`
	// The endpoints paginate at 200 rows.
	Pagination *aaPagination `json:"pagination"`
}

type aaPagination struct {
	Page       int  `json:"page"`
	TotalPages int  `json:"total_pages"`
	HasMore    bool `json:"has_more"`
}

type aaMedianPerformance struct {
	OutputTPS *float64 `json:"median_output_tokens_per_second"`
}

func (p *aaMedianPerformance) speed() *float64 {
	if p == nil {
		return nil
	}
	return p.OutputTPS
}

type aaPerformanceV3 struct {
	OutputTPS *float64 `json:"mean_output_tokens_per_second"`
}

func (p *aaPerformanceV3) speed() *float64 {
	if p == nil {
		return nil
	}
	return p.OutputTPS
}

// fetch reads every page of the score catalog. The rows map is working state
// of this one refresh; complete is false when a later page failed or the page
// bound stopped the walk early.
func (idx *modelScoreIndex) fetch() (rows map[string]modelScore, complete bool, err error) {
	baseURL := idx.url
	payload, err := idx.fetchPage(baseURL, 1)
	// 403 means the key is valid but its tier does not cover this endpoint;
	// the free endpoint serves the public subset of the same shape.
	if scoreErr, ok := err.(*scoreFetchError); ok && scoreErr.status == http.StatusForbidden {
		baseURL = idx.freeURL
		payload, err = idx.fetchPage(baseURL, 1)
	}
	if err != nil {
		return nil, false, err
	}
	rows = scoreRowsFromPayload(payload)
	// aaScoresMaxPages bounds the walk so a publisher-side pagination bug
	// cannot spin the refresh.
	page := 2
	for ; page <= aaScoresMaxPages && morePages(payload, page); page++ {
		next, err := idx.fetchPage(baseURL, page)
		if err != nil {
			// Keep the pages already collected: a partial catalog still beats
			// none, and the row floor rejects a truncated first page.
			logger.Warn("model capability scores: page %d failed (%v), the walk is partial with %d scored models and will be retried", page, err, len(rows))
			return rows, false, nil
		}
		for key, score := range scoreRowsFromPayload(next) {
			if _, seen := rows[key]; !seen {
				rows[key] = score
			}
		}
		payload = next
	}
	// A walk stopped by the page bound while more pages remain is partial.
	if morePages(payload, page) {
		logger.Warn("model capability scores: stopped at the %d-page bound with more pages listed, the walk is partial with %d scored models and will be retried", aaScoresMaxPages, len(rows))
		return rows, false, nil
	}
	return rows, true, nil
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

func (idx *modelScoreIndex) fetchPage(url string, page int) (*aaModelsResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), aaScoresTimeout)
	defer cancel()
	if page > 1 {
		url = fmt.Sprintf("%s?page=%d", url, page)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(aaScoresHeaderName, idx.apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := idx.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &scoreFetchError{status: resp.StatusCode}
	}
	var payload aaModelsResponse
	// A page is 200 rows; the cap keeps an oversized response from growing
	// gateway memory. A truncated body fails to decode and the page is dropped.
	if err := json.NewDecoder(io.LimitReader(resp.Body, aaScoresMaxPageBytes)).Decode(&payload); err != nil {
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
		// Unmeasured speed is published as 0 or null rather than omitted.
		for _, speed := range [...]*float64{entry.PerformanceV3.speed(), entry.Performance.speed(), entry.OutputTPS} {
			if speed != nil && *speed > 0 {
				score.TokensPerSec = speed
				break
			}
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
