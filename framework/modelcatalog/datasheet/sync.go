package datasheet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
)

const (
	urlFetchMaxRetries = 3                // retries after first attempt (4 attempts total)
	urlFetchMaxBackoff = 10 * time.Second // cap for exponential backoff (steps start at 1s)
)

// Total budget for fetching a datasheet across all retries; vars so tests can shorten them.
var (
	pricingFetchTimeout = DefaultPricingTimeout
	paramsFetchTimeout  = DefaultModelParametersTimeout
)

// NewHTTPClient builds the client for a catalog feed download (pricing, model
// parameters, MCP library) whose URL came from config.json or is the built-in
// default; see FeedHTTPClient. It is a var, not a direct call to
// network.NewPrivateNetworkHTTPClient, only so tests can wrap the transport:
// the guarded client builds its own *http.Transport, so swapping
// http.DefaultTransport no longer intercepts these fetches. Without this hook
// every LoadConfig in transports/bifrost-http/lib tests downloads the full
// public datasheets (~29MB), which took that package from minutes to ~35 min
// under -race in CI. Production code must not reassign it.
var NewHTTPClient = network.NewPrivateNetworkHTTPClient

// NewPublicHTTPClient builds the client for a feed URL that was saved through
// the API: every connection is checked against the resolved address at dial
// time and every redirect hop is vetted, so the fetch only ever reaches a public
// address. Behind an egress proxy the dialer only sees the proxy, so the check
// runs on the name before it is sent, and a name the local resolver cannot
// answer is refused rather than left to the proxy to resolve.
//
// On that proxied path the name is checked against the gateway's resolver and
// then sent to the proxy, which resolves it again on its own side. The fetch is
// not pinned to the address that was checked. A feed host whose DNS answers
// differ between the two resolvers can therefore still be reached at an
// address the gateway did not check. That is an accepted limit of the proxied
// path: the egress proxy is the operator's enforcement point there and should
// refuse private destinations itself. Without a proxy the connection is dialed
// to the checked address itself.
//
// A var for the same reason as NewHTTPClient; production code must not reassign it.
var NewPublicHTTPClient = network.NewStrictSSRFSafeHTTPClient

// ErrFileURLNeedsConfigFile is returned when a feed URL that was saved through
// the API turns out to be a file:// URL. Only config.json may name a local file.
var ErrFileURLNeedsConfigFile = errors.New("file:// URLs can only be configured in config.json")

// CheckFeedURL validates an http(s) feed URL before it is fetched. publicOnly is
// true for a URL that was saved through the API: it was accepted as a public
// address, so it is held to that on every sync. A URL from config.json may name
// a host on the operator's own network.
func CheckFeedURL(rawURL string, publicOnly bool) error {
	return bifrost.ValidateExternalURL(rawURL, !publicOnly)
}

// FeedHTTPClient returns the client that downloads a catalog feed. For a URL
// saved through the API (publicOnly) every connection and redirect hop must
// land on a public address, the rule the URL was accepted under, and behind a
// proxy a name that cannot be checked locally is refused. Otherwise it is
// NewHTTPClient, which also reaches private-network hosts. Every feed URL,
// whatever its source, is first resolved locally by CheckFeedURL, so a feed
// host must resolve on the gateway itself.
func FeedHTTPClient(timeout time.Duration, publicOnly bool) *http.Client {
	if publicOnly {
		return NewPublicHTTPClient(timeout)
	}
	return NewHTTPClient(timeout)
}

// feedRequestError keeps the host and transport cause without logging a signed
// request URL. An invalid redirect can also put the Location in the cause.
func feedRequestError(host string, err error) error {
	if requestErr, ok := errors.AsType[*url.Error](err); ok {
		err = requestErr.Err
	}
	if msg := err.Error(); strings.ContainsAny(msg, "?#") || strings.Contains(msg, "://") || strings.Contains(msg, "Location header") {
		return fmt.Errorf("request to %s failed", host)
	}
	return fmt.Errorf("%s: %w", host, err)
}

// SyncMode determines whether a failed download can fall back to stored rows.
type SyncMode uint8

const (
	AutomaticSync SyncMode = iota
	ManualSync
)

// SyncFromURL refreshes pricing with the automatic sync's database fallback.
func (s *Store) SyncFromURL(ctx context.Context) error {
	_, err := s.BeginSync().SyncPricing(ctx, AutomaticSync, nil)
	return err
}

// SyncPricing reports whether it wrote fresh prices. A committed batch counts
// even if reloading the local cache fails. onCommit runs before that reload.
func (a SyncAttempt) SyncPricing(ctx context.Context, mode SyncMode, onCommit func()) (updated bool, err error) {
	s := a.store
	// Only the fetch is bounded so a hung URL cannot starve the DB fallback below.
	fetchCtx, cancel := context.WithTimeout(ctx, pricingFetchTimeout)
	pricingData, err := withRetries(fetchCtx, urlFetchMaxRetries, urlFetchMaxBackoff, func() (map[string]Entry, error) {
		return s.loadPricingFromURL(fetchCtx)
	})
	cancel()
	if err != nil {
		if mode == ManualSync {
			return false, fmt.Errorf("failed to download pricing data: %w", err)
		}
		// URL failed — fall back to existing DB records when we have them.
		if s.configStore != nil {
			records, dbErr := s.configStore.GetModelPrices(ctx)
			if dbErr != nil {
				return false, fmt.Errorf("failed to load pricing data from URL (%v) and failed to get pricing records: %w", err, dbErr)
			}
			if len(records) > 0 {
				if s.logger != nil {
					s.logger.Warn("failed to fetch pricing from URL, falling back to existing database records: %v", err)
				}
				return false, nil
			}
		}
		return false, fmt.Errorf("failed to load pricing data from URL and no existing data available: %w", err)
	}
	if len(pricingData) == 0 {
		if mode == ManualSync {
			return false, errors.New("pricing datasheet contains no records")
		}
		// Without a database, applying an empty feed would erase the last good prices.
		return false, nil
	}

	if s.configStore != nil {
		// One row per (model, provider, mode) before the write: the batched upsert
		// below issues multi-row ON CONFLICT statements, and PostgreSQL rejects a
		// statement whose VALUES list hits the same conflict target twice.
		records := s.resolvePricingRows(pricingData)
		if err := a.commit(func() error {
			return s.configStore.UpsertModelPricesBatch(ctx, records)
		}); err != nil {
			return false, fmt.Errorf("failed to sync pricing data to database: %w", err)
		}

		if onCommit != nil {
			onCommit()
		}
		// A full table read can fail but has no missing-row case. Retry the
		// read alone so a transient failure never repeats the batch write.
		_, err := livestore.RetryRead(ctx, func(ctx context.Context) (bool, error) {
			return true, s.LoadFromDB(ctx)
		}, livestore.RetryWriteErrors())
		if err != nil {
			return true, fmt.Errorf("failed to reload pricing cache: %w", err)
		}
	} else if err := a.publishPricing(pricingData); err != nil {
		return false, err
	}

	if s.logger != nil {
		s.logger.Debug("successfully synced %d pricing records", len(pricingData))
	}
	return true, nil
}

// pricingCandidate is one datasheet row competing for a stored key. Only the datasheet key is
// kept: the full row is converted once, for the winner, so a sync does not copy every large row.
type pricingCandidate struct {
	modelKey string
	exact    bool // the row's own provider is already the stored provider, nothing was folded
}

// beats reports whether c should replace other as the stored row for their shared key. The answer
// depends only on the two rows, never on the order they are visited in.
func (c pricingCandidate) beats(other pricingCandidate) bool {
	if c.exact != other.exact {
		return c.exact
	}
	return c.modelKey < other.modelKey
}

// samePricing reports whether two rows carry identical prices on every cost field, not just the
// base token rates. Options is all pointer fields, so == would compare addresses; its encoding
// compares the values instead (struct fields encode in declaration order, nil ones are omitted), and
// new cost fields are covered without maintenance here. Only rows that fold pay for this.
func samePricing(a, b Entry) bool {
	ea, errA := sonic.Marshal(a.Options)
	eb, errB := sonic.Marshal(b.Options)
	return errA == nil && errB == nil && bytes.Equal(ea, eb)
}

// resolvePricingRows turns the parsed datasheet into one stored row per (model, provider, mode).
// Several datasheet rows can fold onto one key: extractModelName drops the "bedrock_mantle/" prefix
// and normalizeProvider maps both providers to "bedrock". The survivor is chosen by rule so every
// sync of the same datasheet stores the same price: a row whose own provider already is the stored
// provider beats a folded-in one, then the smaller datasheet key wins. Rows come back in key order.
//
// A fold that drops a row with different pricing is logged. When the exact-provider rule picked the
// survivor it is the intended outcome and goes to Debug; when only key order separated the rows the
// choice is arbitrary, so it is a Warn worth looking at.
func (s *Store) resolvePricingRows(pricingData map[string]Entry) []configstoreTables.TableModelPricing {
	winners := make(map[string]pricingCandidate, len(pricingData))
	var losers map[string][]pricingCandidate // stored key -> rows that lost it; empty unless rows fold
	for modelKey, entry := range pricingData {
		// Same identity convertEntryToTablePricing stores the row under. Not makeKeyNormalized:
		// the database keeps each casing as its own row.
		provider := normalizeProvider(entry.Provider)
		key := makeKey(extractModelName(modelKey), provider, entry.Mode)
		cand := pricingCandidate{modelKey: modelKey, exact: entry.Provider == provider}
		cur, taken := winners[key]
		lost := cand
		switch {
		case !taken:
			winners[key] = cand
			continue
		case cand.beats(cur):
			winners[key] = cand
			lost = cur
		}
		if losers == nil {
			losers = make(map[string][]pricingCandidate)
		}
		losers[key] = append(losers[key], lost)
	}

	keys := make([]string, 0, len(winners))
	for key := range winners {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	records := make([]configstoreTables.TableModelPricing, 0, len(keys))
	var byKeyOrder, byRule []string
	for _, key := range keys {
		win := winners[key]
		records = append(records, convertEntryToTablePricing(win.modelKey, pricingData[win.modelKey]))
		var dropped []string
		arbitrary := false
		for _, lost := range losers[key] {
			if samePricing(pricingData[win.modelKey], pricingData[lost.modelKey]) {
				continue
			}
			dropped = append(dropped, lost.modelKey)
			arbitrary = arbitrary || lost.exact == win.exact
		}
		if len(dropped) == 0 {
			continue
		}
		sort.Strings(dropped)
		conflict := fmt.Sprintf("%s kept over %s", win.modelKey, strings.Join(dropped, ", "))
		if arbitrary {
			byKeyOrder = append(byKeyOrder, conflict)
		} else {
			byRule = append(byRule, conflict)
		}
	}
	if s.logger != nil {
		if len(byKeyOrder) > 0 {
			s.logger.Warn("pricing datasheet has %d stored keys where rows with different prices fold onto one key and only datasheet key order chose the kept row (e.g. %s)", len(byKeyOrder), foldExamples(byKeyOrder))
		}
		if len(byRule) > 0 {
			s.logger.Debug("pricing datasheet has %d stored keys where a folded-in row with different prices lost to the row whose provider matches (e.g. %s)", len(byRule), foldExamples(byRule))
		}
	}
	return records
}

// foldExamples joins the first few fold conflicts for a log line.
func foldExamples(conflicts []string) string {
	const shown = 5
	if len(conflicts) > shown {
		conflicts = conflicts[:shown]
	}
	return strings.Join(conflicts, "; ")
}

// LoadFromDB reloads the in-memory pricing cache + datasheet view from the
// config store. Used by the composer at bootstrap and as the gossip
// ReloadFromDB handler on non-leader pods.
func (s *Store) LoadFromDB(ctx context.Context) error {
	if s.configStore == nil {
		return nil
	}
	// Serialize snapshots through publication. A canceled reload can leave
	// the queue while another caller is still reading its snapshot.
	if err := s.pricingLoad.Acquire(ctx, 1); err != nil {
		return fmt.Errorf("waiting to reload pricing: %w", err)
	}
	defer s.pricingLoad.Release(1)
	records, err := s.configStore.GetModelPrices(ctx)
	if err != nil {
		return fmt.Errorf("failed to load pricing from database: %w", err)
	}

	s.mu.Lock()
	s.setPricingRowsUnsafe(records)
	s.mu.Unlock()

	if s.logger != nil {
		s.logger.Debug("loaded %d pricing records from database into memory", len(records))
	}
	return nil
}

// LoadFromURLIntoMemory loads pricing from the URL directly into memory
// (no DB). Used when the composer was built without a config store.
func (s *Store) LoadFromURLIntoMemory(ctx context.Context) error {
	attempt := s.BeginSync()
	pricingData, err := withRetries(ctx, urlFetchMaxRetries, urlFetchMaxBackoff, func() (map[string]Entry, error) {
		return s.loadPricingFromURL(ctx)
	})
	if err != nil {
		return fmt.Errorf("failed to load pricing data from URL: %w", err)
	}
	return attempt.publishPricing(pricingData)
}

func (a SyncAttempt) publishPricing(data map[string]Entry) error {
	return a.commit(func() error {
		a.store.applyPricingData(data)
		return nil
	})
}

// applyPricingData replaces the in-memory pricing cache + datasheet view
// from a freshly-parsed URL payload. Used by the LoadFromURLIntoMemory
// path and the no-configstore SyncFromURL fallback.
func (s *Store) applyPricingData(pricingData map[string]Entry) {
	records := s.resolvePricingRows(pricingData)
	s.mu.Lock()
	s.setPricingRowsUnsafe(records)
	s.mu.Unlock()
}

// FilePathFromURL resolves a parsed file:// URL to a filesystem path,
// supporting both absolute and relative references. Go's url.Parse scatters a
// relative path across different fields depending on its form, so we reassemble
// it here:
//   - file:./x.json or file:x.json -> Opaque ("./x.json")
//   - file://./x.json              -> Host (".") + Path ("/x.json") = "./x.json"
//   - file:///abs/x.json           -> Path ("/abs/x.json")
//   - file://localhost/abs/x.json  -> Path ("/abs/x.json")
//
// Relative paths resolve against the process working directory, matching how the
// sqlite config store treats a relative "path" value.
//
// Exported because every air-gapped source in the catalog resolves file:// URLs
// the same way: the pricing datasheet, the model parameters datasheet, and the
// MCP library catalog (modelcatalog.fetchMCPLibrary).
func FilePathFromURL(parsed *url.URL) string {
	if parsed.Opaque != "" {
		return parsed.Opaque
	}
	if parsed.Host != "" && parsed.Host != "localhost" {
		return parsed.Host + parsed.Path
	}
	return parsed.Path
}

// loadPricingFromURL fetches and parses the pricing datasheet at the
// configured URL. Honors ctx for cancellation.
func (s *Store) loadPricingFromURL(ctx context.Context) (map[string]Entry, error) {
	s.syncCfgMu.RLock()
	rawURL, publicOnly := s.url, s.urlPublicOnly
	s.syncCfgMu.RUnlock()

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("failed to parse pricing URL")
	}

	var data []byte

	if parsed.Scheme == "file" {
		if publicOnly {
			return nil, fmt.Errorf("pricing URL: %w", ErrFileURLNeedsConfigFile)
		}
		data, err = os.ReadFile(FilePathFromURL(parsed))
		if err != nil {
			return nil, fmt.Errorf("failed to read pricing file: %w", err)
		}
	} else {
		if err := CheckFeedURL(rawURL, publicOnly); err != nil {
			return nil, fmt.Errorf("pricing URL validation failed: %w", err)
		}
		// CheckFeedURL screens the configured host once; the guarded
		// client holds every connection and redirect hop to the same policy.
		client := FeedHTTPClient(DefaultPricingTimeout, publicOnly)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create HTTP request: %w", feedRequestError(parsed.Host, err))
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("failed to download pricing data: %w", feedRequestError(parsed.Host, err))
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("failed to download pricing data: HTTP %d", resp.StatusCode)
		}
		data, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to read pricing data response: %w", err)
		}
	}
	var pricingData map[string]Entry
	if err := json.Unmarshal(data, &pricingData); err != nil {
		return nil, fmt.Errorf("failed to unmarshal pricing data: %w", err)
	}
	if s.logger != nil {
		s.logger.Debug("successfully downloaded and parsed %d pricing records", len(pricingData))
	}

	return pricingData, nil
}
