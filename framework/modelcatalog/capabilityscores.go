package modelcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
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
// spends one refresh for every consumer instead of one per client against a
// shared daily quota, and gives every consumer reading /v1/models the same
// numbers.
//
// The feature is on while Config.ArtificialAnalysisAPIKey is set. The sync
// worker refreshes the scores on CapabilityScoresSyncInterval, and
// EnrichListModelsResponse attaches them. Without a key no score request
// leaves the gateway and the field is absent, never fabricated.
//
// Only the per-model indices are published. The publisher's model-level
// output speed is measured on one provider endpoint that the model listing
// does not name, so it would be wrong for every other provider serving the
// model; it is left out.

const (
	// DefaultCapabilityScoresSyncInterval is how often the scores are refreshed
	// when the config does not say. The publisher's quota is a fixed daily
	// window per organisation, so the cadence is long.
	DefaultCapabilityScoresSyncInterval = 6 * time.Hour
	// MinimumCapabilityScoresSyncIntervalSec is the floor for the interval.
	MinimumCapabilityScoresSyncIntervalSec = int64(3600)
	// MaximumCapabilityScoresSyncIntervalSec is the ceiling for the interval
	// (one year), which keeps the interval and the row TTL derived from it
	// representable as a time.Duration.
	MaximumCapabilityScoresSyncIntervalSec = int64(365 * 24 * 3600)
	// capabilityScoresRetryWait is how long a failed or partial refresh waits
	// before the sync worker tries again.
	capabilityScoresRetryWait = time.Hour

	aaScoresSource     = "artificialanalysis.ai"
	aaScoresTimeout    = 15 * time.Second
	aaScoresMinRows    = 64
	aaScoresMaxPages   = 12
	aaScoresHeaderName = "x-api-key"
	// aaScoresMaxPageBytes caps one decoded page of the score endpoint.
	aaScoresMaxPageBytes = 8 << 20
	// aaScoresRowTTLFactor: a score row outlives the refresh that wrote it by this
	// many intervals. Every successful refresh rewrites the rows it received, so
	// a row expires only when the publisher drops the model or refreshes keep
	// failing.
	aaScoresRowTTLFactor = 4

	capabilityScoresTable         = "model_capability_scores"
	capabilityScoresResolvedTable = "model_capability_scores_resolved"
)

// Score endpoints. The free endpoint serves the public subset of the same
// shape and accepts any tier's key, so a key whose tier does not cover the
// full endpoint (403) still gets the headline indices. Vars only so tests can
// point a catalog at a local server; production code must not reassign them.
var (
	aaScoresURL     = "https://artificialanalysis.ai/api/v2/language/models"
	aaScoresFreeURL = "https://artificialanalysis.ai/api/v2/language/models/free"
)

// errScoresRedirectOffHost refuses a redirect that would carry the API key to
// another host or down to plain http.
var errScoresRedirectOffHost = errors.New("capability scores: refusing a redirect off the score host")

// capabilityScores holds the score rows and the refresh state. The rows and
// every *schemas.ModelBenchmarks handed out are never changed after they are
// stored, so listed models share them.
type capabilityScores struct {
	client  *http.Client
	url     string
	freeURL string
	logger  schemas.Logger

	// rows maps the publisher's folded slug to its scores.
	rows *livestore.Table[string, *schemas.ModelBenchmarks]
	// resolved memoizes a listed model's lookup until the next refresh.
	resolved *livestore.Table[string, *schemas.ModelBenchmarks]
	gen      atomic.Uint64

	enabled    atomic.Bool
	interval   atomic.Int64 // nanoseconds
	refreshing atomic.Bool

	mu          sync.Mutex // guards apiKey, syncedAt and attemptedAt
	apiKey      string
	syncedAt    time.Time
	attemptedAt time.Time
}

func newCapabilityScores(live *livestore.Store, logger schemas.Logger) (*capabilityScores, error) {
	s := &capabilityScores{
		url:     aaScoresURL,
		freeURL: aaScoresFreeURL,
		logger:  logger,
		client: &http.Client{
			// The API purpose client follows the gateway's global proxy.
			Transport:     network.DefaultTransport(network.ClientPurposeAPI),
			CheckRedirect: sameHostRedirect,
		},
	}
	s.interval.Store(int64(DefaultCapabilityScoresSyncInterval))
	ctx := context.Background()
	var err error
	if s.rows, err = live.NewTable[string, *schemas.ModelBenchmarks](ctx, capabilityScoresTable); err != nil {
		return nil, err
	}
	if s.resolved, err = live.NewTable[string, *schemas.ModelBenchmarks](ctx, capabilityScoresResolvedTable, livestore.WithGeneration(s.gen.Load)); err != nil {
		return nil, err
	}
	return s, nil
}

// sameHostRedirect follows a redirect only to the host and scheme of the
// original request: Go's client strips Authorization and cookies on a host
// change but not x-api-key.
func sameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("capability scores: stopped after 10 redirects")
	}
	if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
		return errScoresRedirectOffHost
	}
	return nil
}

// resolveCapabilityScoresConfig reads the key and interval from config. A nil
// or non-positive interval uses the default, and one outside the floor and
// ceiling is clamped to them.
func resolveCapabilityScoresConfig(config *Config) (apiKey string, interval time.Duration) {
	interval = DefaultCapabilityScoresSyncInterval
	if config == nil {
		return "", interval
	}
	if config.ArtificialAnalysisAPIKey != nil {
		apiKey = strings.TrimSpace(config.ArtificialAnalysisAPIKey.GetValue())
	}
	if v := config.CapabilityScoresSyncInterval; v != nil && *v > 0 {
		interval = time.Duration(min(max(*v, MinimumCapabilityScoresSyncIntervalSec), MaximumCapabilityScoresSyncIntervalSec)) * time.Second
	}
	return apiKey, interval
}

// configure applies a key and interval. It reports whether the key changed to
// a non-empty one, so the caller starts a refresh for it. Removing the key
// drops every stored score.
func (s *capabilityScores) configure(apiKey string, interval time.Duration) (refreshNow bool) {
	s.interval.Store(int64(interval))
	s.mu.Lock()
	changed := apiKey != s.apiKey
	if changed {
		s.apiKey = apiKey
		s.syncedAt, s.attemptedAt = time.Time{}, time.Time{}
	}
	s.mu.Unlock()
	s.enabled.Store(apiKey != "")
	if changed && apiKey == "" {
		s.rows.Flush()
		s.resolved.Flush()
		s.gen.Add(1)
	}
	return changed && apiKey != ""
}

// due reports whether the sync worker should refresh now: a key is set, the
// last complete refresh is an interval old, and the last attempt is at least
// capabilityScoresRetryWait old.
func (s *capabilityScores) due(now time.Time) bool {
	if !s.enabled.Load() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return now.Sub(s.syncedAt) >= time.Duration(s.interval.Load()) && now.Sub(s.attemptedAt) >= capabilityScoresRetryWait
}

// refresh fetches the score catalog and stores it. A short payload is a stub,
// a truncated mirror or an intercepted transport: it is discarded and the rows
// already stored stay. A partial walk (a later page failed, or the page bound
// cut it short) stores what it read but does not count as a complete refresh,
// so the worker tries again after capabilityScoresRetryWait. Only one refresh
// runs at a time.
func (s *capabilityScores) refresh(ctx context.Context) {
	if !s.refreshing.CompareAndSwap(false, true) {
		return
	}
	defer s.refreshing.Store(false)
	s.mu.Lock()
	apiKey := s.apiKey
	s.attemptedAt = time.Now()
	s.mu.Unlock()
	if apiKey == "" {
		return
	}
	rows, complete, err := s.fetch(ctx, apiKey)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.apiKey != apiKey {
		// The key changed or was removed while this refresh ran.
		return
	}
	switch {
	case err != nil:
		s.warn("model capability scores: refresh failed, keeping stored scores: %v", err)
		return
	case len(rows) < aaScoresMinRows:
		s.warn("model capability scores: refresh returned %d scored models (fewer than %d), keeping stored scores", len(rows), aaScoresMinRows)
		return
	}
	ttl := aaScoresRowTTLFactor * time.Duration(s.interval.Load())
	for key, score := range rows {
		s.rows.PutWithTTL(key, score, ttl)
	}
	s.gen.Add(1)
	if complete {
		s.syncedAt = time.Now()
	}
}

func (s *capabilityScores) warn(format string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(format, args...)
	}
}

// lookup returns the scores for a listed model, or nil. model is the name
// without the provider prefix; alias is the provider model it stands for. The
// answer is memoized until the next refresh, so a listing resolves each model
// once per refresh and a hit allocates nothing for a model without an alias.
// The result is shared and must not be changed.
func (s *capabilityScores) lookup(model string, alias *string) *schemas.ModelBenchmarks {
	if s == nil || !s.enabled.Load() || model == "" {
		return nil
	}
	key := model
	if alias != nil && *alias != "" {
		key = *alias + "\x00" + model
	}
	return s.resolved.GetOrCompute(key, func() (*schemas.ModelBenchmarks, time.Duration, bool) {
		b, rowKey := s.resolve(model, alias)
		if b == nil {
			return nil, catalogNegativeTTL, true
		}
		// The memo lasts at most one interval and never outlives the row it read,
		// so a row that expires without a refresh stops being reported.
		ttl := time.Duration(s.interval.Load())
		if expires, ok := s.rows.Expiry(rowKey); ok {
			left := time.Until(expires)
			if left <= 0 {
				return nil, catalogNegativeTTL, true
			}
			ttl = min(ttl, left)
		}
		return b, ttl, true
	})
}

// resolve finds the score row for a model through the candidate forms of its
// name and returns it with its row key. The alias, the provider model the
// listed name stands for, is tried first, so when both have rows the alias
// target's scores win. An alias with no row of its own (a deployment name)
// falls back to the listed name, as the pricing lookup does.
func (s *capabilityScores) resolve(model string, alias *string) (*schemas.ModelBenchmarks, string) {
	var buf [2 * maxResolutionCandidates]string
	names := buf[:0]
	if alias != nil && *alias != "" {
		names = appendResolutionCandidates(names, *alias)
	}
	names = appendResolutionCandidates(names, model)
	for _, cand := range names {
		if key := scoreKey(cand); key != "" {
			if score, ok := s.rows.Get(key); ok {
				return score, key
			}
		}
	}
	return nil, ""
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

type aaModelsResponse struct {
	Data []struct {
		Slug string `json:"slug"`
		// The publisher marks an index that was not measured with an explicit
		// null; a float64 would fold that to 0 and publish a fabricated
		// worst-possible score, so the value must stay optional.
		Evaluations map[string]*float64 `json:"evaluations"`
	} `json:"data"`
	// The endpoints paginate at 200 rows.
	Pagination *aaPagination `json:"pagination"`
}

type aaPagination struct {
	Page       int  `json:"page"`
	TotalPages int  `json:"total_pages"`
	HasMore    bool `json:"has_more"`
}

// fetch reads every page of the score catalog. complete is false when a later
// page failed or the page bound stopped the walk early.
func (s *capabilityScores) fetch(ctx context.Context, apiKey string) (rows map[string]*schemas.ModelBenchmarks, complete bool, err error) {
	baseURL := s.url
	payload, err := s.fetchPage(ctx, apiKey, baseURL, 1)
	// 403 means the key is valid but its tier does not cover this endpoint;
	// the free endpoint serves the public subset of the same shape.
	var scoreErr *scoreFetchError
	if errors.As(err, &scoreErr) && scoreErr.status == http.StatusForbidden {
		baseURL = s.freeURL
		payload, err = s.fetchPage(ctx, apiKey, baseURL, 1)
	}
	if err != nil {
		return nil, false, err
	}
	rows = scoreRowsFromPayload(payload)
	// aaScoresMaxPages bounds the walk so a publisher-side pagination bug
	// cannot spin the refresh.
	page := 2
	for ; page <= aaScoresMaxPages && morePages(payload, page); page++ {
		next, err := s.fetchPage(ctx, apiKey, baseURL, page)
		if err != nil {
			// Keep the pages already collected: a partial catalog still beats
			// none, and the row floor rejects a truncated first page.
			s.warn("model capability scores: page %d failed (%v), the walk is partial with %d scored models and will be retried", page, err, len(rows))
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
		s.warn("model capability scores: stopped at the %d-page bound with more pages listed, the walk is partial with %d scored models and will be retried", aaScoresMaxPages, len(rows))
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

func (s *capabilityScores) fetchPage(ctx context.Context, apiKey, url string, page int) (*aaModelsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, aaScoresTimeout)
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
	resp, err := s.client.Do(req)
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

func scoreRowsFromPayload(payload *aaModelsResponse) map[string]*schemas.ModelBenchmarks {
	if payload == nil {
		return nil
	}
	rows := make(map[string]*schemas.ModelBenchmarks, len(payload.Data))
	for _, entry := range payload.Data {
		key := scoreKey(entry.Slug)
		if key == "" {
			continue
		}
		score := &schemas.ModelBenchmarks{
			Intelligence: entry.Evaluations["artificial_analysis_intelligence_index"],
			Coding:       entry.Evaluations["artificial_analysis_coding_index"],
			// Agentic scoring is the closest published proxy for tool-driven
			// work, so it is exposed alongside rather than chosen for the
			// consumer.
			Agentic: entry.Evaluations["artificial_analysis_agentic_index"],
			Source:  aaScoresSource,
		}
		if score.Intelligence == nil && score.Coding == nil && score.Agentic == nil {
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
