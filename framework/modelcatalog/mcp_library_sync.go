package modelcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"gorm.io/gorm"
)

const (
	urlFetchMaxRetries     = 3                // retries after the first attempt (4 attempts total)
	urlFetchMaxBackoff     = 10 * time.Second // cap for exponential backoff (steps start at 1s)
	retryBackoffMin        = time.Second      // initial wait before the first retry
	maxMCPLibraryBodyBytes = 50 << 20         // 50 MiB — hard cap on the catalog payload to prevent OOM
)

// isFileURL reports whether rawURL points at a local catalog file rather than a
// remote endpoint. Used to skip network-shaped retry behaviour on the air-gapped
// path. An unparseable URL is treated as non-file so it still flows into the
// normal validation and error reporting in fetchMCPLibrary.
func isFileURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	return err == nil && parsed.Scheme == "file"
}

// permanentFetchError marks a catalog fetch failure that a retry cannot fix,
// such as malformed JSON or an HTTP 4xx other than 408 and 429, so withRetries
// returns it at once. Its message is the wrapped error's.
type permanentFetchError struct{ err error }

// Error returns the wrapped error's message unchanged.
func (e *permanentFetchError) Error() string { return e.err.Error() }

// Unwrap exposes the wrapped error to errors.Is and errors.As.
func (e *permanentFetchError) Unwrap() error { return e.err }

// withRetries runs op up to maxRetries+1 times, waiting with exponential
// backoff (starting at retryBackoffMin, capped at maxBackoff) between attempts.
// It returns the first successful result or the last error; a
// *permanentFetchError ends the attempts at once. The context is honored during
// both the operation and the backoff waits.
func withRetries[T any](ctx context.Context, maxRetries int, maxBackoff time.Duration, op func() (T, error)) (T, error) {
	var zero T
	if maxRetries < 0 {
		maxRetries = 0
	}
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		default:
		}

		if attempt > 0 {
			backoff := retryBackoffMin * time.Duration(1<<uint(attempt-1))
			if maxBackoff > 0 && backoff > maxBackoff {
				backoff = maxBackoff
			}
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-time.After(backoff):
			}
		}
		v, err := op()
		if err == nil {
			return v, nil
		}
		if _, permanent := errors.AsType[*permanentFetchError](err); permanent {
			return zero, err
		}
		lastErr = err
	}
	return zero, lastErr
}

// MCPLibraryEntry is the JSON shape a single server has in the remote MCP
// library catalog (the payload fetched from DefaultMCPLibraryURL / custom URL).
// The catalog carries no slug; it is derived from Name at sync time via
// Slugify. The remaining fields map onto TableMCPLibrary minus the DB-managed
// fields (ID, Slug, CreatedAt, UpdatedAt).
type MCPLibraryEntry struct {
	Name               string                    `json:"name"`
	Description        string                    `json:"description,omitempty"`
	Category           string                    `json:"category,omitempty"`
	ConnectionType     schemas.MCPConnectionType `json:"connection_type"`
	ConnectionURL      string                    `json:"connection_url,omitempty"`
	StdioConfig        *schemas.MCPStdioConfig   `json:"stdio_config,omitempty"`
	AuthType           schemas.MCPAuthType       `json:"auth_type,omitempty"`
	RequiredHeaderKeys []string                  `json:"required_header_keys,omitempty"`
	IconURL            string                    `json:"icon_url,omitempty"`
	DocsURL            string                    `json:"docs_url,omitempty"`
	Publisher          string                    `json:"publisher,omitempty"`
	Tags               []string                  `json:"tags,omitempty"`
	Metadata           map[string]any            `json:"metadata,omitempty"`
}

// MCPLibraryPayload is the top-level JSON envelope returned by the remote
// MCP library catalog endpoint.
type MCPLibraryPayload struct {
	Servers       []MCPLibraryEntry `json:"servers"`
	LastUpdatedAt string            `json:"lastUpdatedAt,omitempty"`
}

// SyncMCPLibrary fetches the MCP server catalog from url, parses the JSON
// payload, and upserts each row into the mcp_library table keyed by slug.
// Returns the number of rows upserted.
//
// The function is intentionally stateless and operates directly on the
// ConfigStore so it can be called from both the force-sync handler and the
// background worker without needing a dedicated manager struct.
//
// The URL is fetched under the config.json rule: a host on the operator's own
// network and a file:// URL are allowed. Use SyncMCPLibraryPublicOnly for a URL
// that was saved through the API.
func SyncMCPLibrary(ctx context.Context, url string, store configstore.ConfigStore) (int, error) {
	return syncMCPLibraryFrom(ctx, url, false, store)
}

// SyncMCPLibraryPublicOnly is SyncMCPLibrary for a URL that was saved through
// the API. The API accepts only a public http(s) address, so the sync holds
// every connection and redirect hop to a public address and refuses file://.
func SyncMCPLibraryPublicOnly(ctx context.Context, url string, store configstore.ConfigStore) (int, error) {
	return syncMCPLibraryFrom(ctx, url, true, store)
}

// syncMCPLibraryFrom fetches the MCP library catalog at url and stores it, returning the number
// of servers stored. publicOnly selects the fetch rule: true holds every connection and redirect
// hop to a public address and refuses file://, false is the config.json rule.
func syncMCPLibraryFrom(ctx context.Context, url string, publicOnly bool, store configstore.ConfigStore) (int, error) {
	if url == "" {
		url = DefaultMCPLibraryURL
	}

	// A local catalog file either exists or it does not; retrying with backoff
	// only adds boot latency on an air-gapped host with a bad path. Retries stay
	// on the network path where a transient failure is plausible.
	maxRetries := urlFetchMaxRetries
	if isFileURL(url) {
		maxRetries = 0
	}

	entries, err := withRetries(ctx, maxRetries, urlFetchMaxBackoff, func() ([]MCPLibraryEntry, error) {
		return fetchMCPLibrary(ctx, url, publicOnly)
	})
	if err != nil {
		return 0, fmt.Errorf("failed to fetch MCP library from %s: %w", url, err)
	}

	if len(entries) == 0 {
		return 0, nil
	}

	// Load the slugs the sync must not touch: org-internal ("custom") rows and
	// soft-deleted ("tombstoned") rows. A remote payload entry whose slug is in
	// this set is skipped silently so the rest of the payload still seeds.
	protected, err := store.GetProtectedMCPLibrarySlugs(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to load protected MCP library slugs: %w", err)
	}
	protectedSet := make(map[string]bool, len(protected))
	for _, slug := range protected {
		protectedSet[slug] = true
	}

	// Upsert all entries in a single transaction.
	count := 0
	err = store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		seen := make(map[string]bool, len(entries))
		for i := range entries {
			e := &entries[i]
			if e.Name == "" {
				continue // skip malformed entries
			}
			// Skip entries the publish API would reject: an unknown connection
			// or auth type, or a missing URL or stdio command.
			if ValidateMCPLibraryEntry(e.ConnectionType, e.ConnectionURL, e.StdioConfig, e.AuthType) != nil {
				continue
			}
			// The catalog payload carries no slug; derive it from the name,
			// matching the slug generation used for custom library entries.
			slug := Slugify(e.Name)
			if slug == "" {
				continue // name had no slug-able content
			}
			if protectedSet[slug] {
				continue // never overwrite custom or tombstoned rows
			}
			if seen[slug] {
				continue // deduplicate within the payload
			}
			seen[slug] = true

			now := time.Now()
			row := &configstoreTables.TableMCPLibrary{
				Slug:               slug,
				Name:               e.Name,
				Description:        e.Description,
				Category:           e.Category,
				ConnectionType:     e.ConnectionType,
				ConnectionURL:      e.ConnectionURL,
				StdioConfig:        e.StdioConfig,
				AuthType:           e.AuthType,
				RequiredHeaderKeys: e.RequiredHeaderKeys,
				IconURL:            e.IconURL,
				DocsURL:            e.DocsURL,
				Publisher:          e.Publisher,
				Tags:               e.Tags,
				Metadata:           e.Metadata,
				Source:             "remote",
				CreatedAt:          now,
				UpdatedAt:          now,
			}
			if err := store.UpsertMCPLibraryEntry(ctx, row, tx); err != nil {
				return fmt.Errorf("failed to upsert MCP library entry %q: %w", slug, err)
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("failed to sync MCP library to database: %w", err)
	}

	return count, nil
}

// syncMCPLibrary is the ModelCatalog method called by the background sync worker
// and ForceReloadPricing. It delegates to the stateless SyncMCPLibrary function
// using the catalog's configured URL and config store.
func (mc *ModelCatalog) syncMCPLibrary(ctx context.Context) error {
	if mc.shouldSyncGate != nil && !mc.shouldSyncGate(ctx) {
		mc.logger.Debug("MCP library sync cancelled by custom gate")
		return nil
	}
	_, err := mc.syncMCPLibraryNow(ctx)
	return err
}

// ForceReloadMCPLibrary triggers an immediate MCP library sync from the current
// configured source and advances the MCP library sync timer on success.
func (mc *ModelCatalog) ForceReloadMCPLibrary(ctx context.Context) (int, error) {
	if mc.shouldSyncGate != nil && !mc.shouldSyncGate(ctx) {
		mc.logger.Debug("MCP library sync cancelled by custom gate")
		return 0, nil
	}
	count, err := mc.syncMCPLibraryNow(ctx)
	if err != nil {
		return 0, err
	}
	mc.syncMu.Lock()
	mc.lastMCPLibrarySyncedAt = time.Now()
	mc.syncMu.Unlock()
	return count, nil
}

func (mc *ModelCatalog) syncMCPLibraryNow(ctx context.Context) (int, error) {
	if mc.configStore == nil {
		return 0, nil
	}
	url, publicOnly := mc.getMCPLibraryURL()
	count, err := syncMCPLibraryFrom(ctx, url, publicOnly, mc.configStore)
	if err != nil {
		return 0, err
	}
	mc.logger.Info("MCP library sync completed: %d entries synced from %s", count, url)
	return count, nil
}

// getMCPLibraryURL returns the MCP library URL and whether it is fetched under
// the public-address rule, read together under the mutex.
func (mc *ModelCatalog) getMCPLibraryURL() (string, bool) {
	mc.syncMu.RLock()
	defer mc.syncMu.RUnlock()
	return mc.mcpLibraryURL, mc.mcpLibraryURLPublicOnly
}

// fetchMCPLibrary downloads and parses the MCP library JSON from the given URL.
// publicOnly is true for a URL that was saved through the API (see
// datasheet.FeedHTTPClient).
func fetchMCPLibrary(ctx context.Context, rawURL string, publicOnly bool) ([]MCPLibraryEntry, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, &permanentFetchError{fmt.Errorf("failed to parse MCP library URL: %w", err)}
	}

	var data []byte
	if parsed.Scheme == "file" {
		if publicOnly {
			return nil, &permanentFetchError{fmt.Errorf("MCP library URL: %w", datasheet.ErrFileURLNeedsConfigFile)}
		}
		// Resolve through the shared datasheet helper so relative
		// (file://./servers.json) and localhost-host (file://localhost/abs/...)
		// forms work here exactly as they do for the pricing datasheets.
		f, err := os.Open(datasheet.FilePathFromURL(parsed))
		if err != nil {
			return nil, fmt.Errorf("failed to open MCP library file: %w", err)
		}
		defer f.Close()
		data, err = io.ReadAll(io.LimitReader(f, maxMCPLibraryBodyBytes+1))
		if err != nil {
			return nil, fmt.Errorf("failed to read MCP library file: %w", err)
		}
		if int64(len(data)) > maxMCPLibraryBodyBytes {
			return nil, fmt.Errorf("MCP library file exceeds %d bytes", maxMCPLibraryBodyBytes)
		}
	} else {
		if err := datasheet.CheckFeedURL(rawURL, publicOnly); err != nil {
			return nil, fmt.Errorf("MCP library URL validation failed: %w", err)
		}
		client := datasheet.FeedHTTPClient(DefaultMCPLibraryTimeout, publicOnly)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create HTTP request: %w", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("failed to download MCP library data: %w", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			err := fmt.Errorf("failed to download MCP library data: HTTP %d", resp.StatusCode)
			// A 4xx other than 408 and 429 answers the same on a retry.
			if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
				return nil, &permanentFetchError{err}
			}
			return nil, err
		}

		data, err = io.ReadAll(io.LimitReader(resp.Body, maxMCPLibraryBodyBytes+1))
		if err != nil {
			return nil, fmt.Errorf("failed to read MCP library response: %w", err)
		}
		if int64(len(data)) > maxMCPLibraryBodyBytes {
			return nil, &permanentFetchError{fmt.Errorf("MCP library response exceeds %d bytes", maxMCPLibraryBodyBytes)}
		}
	}

	var payload MCPLibraryPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, &permanentFetchError{fmt.Errorf("failed to unmarshal MCP library data: %w", err)}
	}

	return payload.Servers, nil
}

// ValidateMCPLibraryEntry applies the connection and auth checks every library
// entry must pass, whether published through the API or synced from the
// catalog. An empty authType counts as "none".
func ValidateMCPLibraryEntry(connectionType schemas.MCPConnectionType, connectionURL string, stdioConfig *schemas.MCPStdioConfig, authType schemas.MCPAuthType) error {
	switch connectionType {
	case schemas.MCPConnectionTypeHTTP, schemas.MCPConnectionTypeSSE:
		if strings.TrimSpace(connectionURL) == "" {
			return errors.New("connection_url is required for http/sse connection types")
		}
	case schemas.MCPConnectionTypeSTDIO:
		if stdioConfig == nil || strings.TrimSpace(stdioConfig.Command) == "" {
			return errors.New("stdio_config.command is required for stdio connection type")
		}
	default:
		return errors.New("connection_type must be one of: http, stdio, sse")
	}
	switch authType {
	case "", schemas.MCPAuthTypeNone, schemas.MCPAuthTypeHeaders, schemas.MCPAuthTypeOauth,
		schemas.MCPAuthTypePerUserOauth, schemas.MCPAuthTypePerUserHeaders,
		schemas.MCPAuthTypeTokenExchange, schemas.MCPAuthTypeClientCredentials, schemas.MCPAuthTypeAWSSigV4:
		return nil
	default:
		return errors.New("invalid auth_type")
	}
}

// Slugify derives a URL/identifier-safe slug from a display name: lowercase,
// non-alphanumeric runs collapsed to a single "-", and leading/trailing "-"
// trimmed. Used to key custom library entries off their name so the existing
// unique slug index detects duplicates. Returns "" for names with no
// alphanumeric content (the caller rejects an empty slug).
//
// NOTE: only ASCII letters and digits are retained — accented/unicode characters
// (e.g. "données") are stripped, which may produce unexpected slugs for non-ASCII
// names. This is intentional to keep slugs URL-safe without a transliteration
// dependency; callers should be aware of this limitation.
func Slugify(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
