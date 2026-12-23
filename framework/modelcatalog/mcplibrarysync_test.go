package modelcatalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/stretchr/testify/require"
)

func TestFetchMCPLibraryFromFileURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "servers.json")
	payload := `{"servers":[{"name":"Filesystem","connection_type":"stdio","auth_type":"none"}]}`
	require.NoError(t, os.WriteFile(path, []byte(payload), 0o600))

	entries, err := fetchMCPLibrary(context.Background(), "file://"+path, false)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "Filesystem", entries[0].Name)
	require.Equal(t, schemas.MCPConnectionTypeSTDIO, entries[0].ConnectionType)
}

// TestFetchMCPLibraryFromRelativeFileURL covers the air-gapped path where the
// catalog is referenced relatively (baked into an image next to the binary, or
// mounted at a path relative to the working directory) rather than by absolute
// path. url.Parse scatters these forms across Opaque/Host/Path, so the fetch has
// to go through datasheet.FilePathFromURL to reassemble them. Reading
// parsed.Path directly resolves every case below to the wrong path.
func TestFetchMCPLibraryFromRelativeFileURL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	payload := `{"servers":[{"name":"Filesystem","connection_type":"stdio","auth_type":"none"}]}`
	require.NoError(t, os.WriteFile(path, []byte(payload), 0o600))

	// Relative forms resolve against the process working directory, so run from
	// the catalog's directory. t.Chdir restores the previous directory on cleanup.
	t.Chdir(dir)

	for _, rawURL := range []string{
		"file://./servers.json",
		"file:./servers.json",
		"file:servers.json",
		"file://localhost" + path,
	} {
		t.Run(rawURL, func(t *testing.T) {
			entries, err := fetchMCPLibrary(context.Background(), rawURL, false)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, "Filesystem", entries[0].Name)
		})
	}
}

// TestSyncMCPLibraryMissingFileFailsAtOnce checks that a file:// catalog path that does not exist
// fails the sync with the open error on the first attempt. Boot logs it and carries on with an
// empty library; retrying with backoff would only delay that by about 7s.
func TestSyncMCPLibraryMissingFileFailsAtOnce(t *testing.T) {
	missing := "file://" + filepath.Join(t.TempDir(), "missing.json")
	start := time.Now()
	// The fetch fails before the store is used, so none is passed.
	_, err := SyncMCPLibrary(context.Background(), missing, nil)
	require.ErrorContains(t, err, "failed to open MCP library file")
	require.Less(t, time.Since(start), time.Second, "a missing catalog file must not be retried")
}

// TestIsFileURL guards the retry carve-out: a local catalog file either exists
// or it does not, so retrying with backoff only adds boot latency.
func TestIsFileURL(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{
		"file:///opt/bifrost/servers.json":  true,
		"file://./servers.json":             true,
		"file:servers.json":                 true,
		"https://getbifrost.ai/mcp-library": false,
		"http://internal.corp/mcp-library":  false,
		"":                                  false,
		"://not a url":                      false,
	}
	for rawURL, want := range cases {
		if got := isFileURL(rawURL); got != want {
			t.Errorf("isFileURL(%q) = %v, want %v", rawURL, got, want)
		}
	}
}

// TestResolveMCPLibrarySyncInterval pins the disabled sentinel: 0 means "never
// sync in the background" for air-gapped deployments, while nil and corrupted
// negatives fall back to the default cadence.
func TestResolveMCPLibrarySyncInterval(t *testing.T) {
	t.Parallel()

	require.Equal(t, DefaultSyncInterval, resolveMCPLibrarySyncInterval(nil))
	require.Equal(t, DefaultSyncInterval, resolveMCPLibrarySyncInterval(&Config{}))
	require.Equal(t, time.Duration(0), resolveMCPLibrarySyncInterval(&Config{MCPLibrarySyncInterval: new(MCPLibrarySyncDisabled)}))
	require.Equal(t, DefaultSyncInterval, resolveMCPLibrarySyncInterval(&Config{MCPLibrarySyncInterval: new(int64(-1))}))
	require.Equal(t, 2*time.Hour, resolveMCPLibrarySyncInterval(&Config{MCPLibrarySyncInterval: new(int64(7200))}))
}

// TestMCPLibrarySyncDue verifies the background ticker never fires a catalog
// sync once the interval is the disabled sentinel. That is what stops an
// air-gapped gateway from dialing the default endpoint on every tick forever.
func TestMCPLibrarySyncDue(t *testing.T) {
	t.Parallel()

	never := time.Time{}
	recent := time.Now()
	stale := time.Now().Add(-48 * time.Hour)

	// Disabled: not due even when the catalog has never synced.
	require.False(t, mcpLibrarySyncDue(never, 0))
	require.False(t, mcpLibrarySyncDue(stale, 0))

	// Enabled: due on first run and once the interval has elapsed.
	require.True(t, mcpLibrarySyncDue(never, DefaultSyncInterval))
	require.True(t, mcpLibrarySyncDue(stale, DefaultSyncInterval))
	require.False(t, mcpLibrarySyncDue(recent, DefaultSyncInterval))

	// Corrupted negative falls back to the default cadence rather than
	// silently behaving like the disabled sentinel.
	require.True(t, mcpLibrarySyncDue(stale, -time.Second))
	require.False(t, mcpLibrarySyncDue(recent, -time.Second))
}

func TestWithRetries_TableDriven(t *testing.T) {
	t.Parallel()

	errTransient := errors.New("transient")

	tests := []struct {
		name       string
		maxRetries int
		maxBackoff time.Duration
		// failCount is how many times op fails before succeeding.
		// Set to -1 to always fail.
		failCount    int
		ctxTimeout   time.Duration // 0 means no timeout
		wantAttempts int
		wantVal      string
		wantErr      error
	}{
		{
			name:         "succeeds after N retries",
			maxRetries:   3,
			maxBackoff:   time.Millisecond,
			failCount:    2,
			wantAttempts: 3,
			wantVal:      "ok",
		},
		{
			name:         "succeeds on first attempt",
			maxRetries:   3,
			maxBackoff:   time.Millisecond,
			failCount:    0,
			wantAttempts: 1,
			wantVal:      "ok",
		},
		{
			name:         "exhausts all retries",
			maxRetries:   2,
			maxBackoff:   time.Millisecond,
			failCount:    -1,
			wantAttempts: 3, // 1 initial + 2 retries
			wantErr:      errTransient,
		},
		{
			// maxBackoff left high so the first retry's backoff wait (1s,
			// from retryBackoffMin) outlasts the 20ms ctx timeout, forcing
			// cancellation during the wait rather than after exhausting
			// retries.
			name:       "context cancelled before success",
			maxRetries: 5,
			maxBackoff: time.Second,
			failCount:  -1,
			ctxTimeout: 20 * time.Millisecond,
			wantErr:    context.DeadlineExceeded,
		},
		{
			name:         "backoff does not exceed cap",
			maxRetries:   6,
			maxBackoff:   2 * time.Millisecond,
			failCount:    -1,
			wantAttempts: 7, // 1 initial + 6 retries
			wantErr:      errTransient,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			var cancel context.CancelFunc
			if tt.ctxTimeout > 0 {
				ctx, cancel = context.WithTimeout(ctx, tt.ctxTimeout)
				defer cancel()
			}

			attempts := 0
			start := time.Now()

			op := func() (string, error) {
				attempts++
				if tt.failCount < 0 || attempts <= tt.failCount {
					return "", errTransient
				}
				return "ok", nil
			}

			val, err := withRetries(ctx, tt.maxRetries, tt.maxBackoff, op)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.Empty(t, val)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantVal, val)
			}

			if tt.wantAttempts > 0 {
				require.Equal(t, tt.wantAttempts, attempts)
			}

			// For the context-cancellation case, verify that attempts stopped
			// early (well before maxRetries+1).
			if tt.ctxTimeout > 0 {
				require.Less(t, attempts, tt.maxRetries+1,
					"expected context cancellation to stop retries early")
			}

			// For the backoff-cap case, verify total elapsed time stays
			// bounded. With maxBackoff=2ms and 6 retries, uncapped
			// exponential would be 1+2+4+8+16+32 = 63ms. Capped at 2ms
			// it's at most 6*2 = 12ms. We allow a generous margin.
			if tt.name == "backoff does not exceed cap" {
				elapsed := time.Since(start)
				require.Less(t, elapsed, 200*time.Millisecond,
					"total elapsed time suggests backoff was not capped")
			}
		})
	}
}

// TestFetchMCPLibraryRefusesRedirectToLinkLocal: a reachable catalog host that
// redirects to the cloud metadata address must be refused at the redirect hop.
func TestFetchMCPLibraryRefusesRedirectToLinkLocal(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirect.Close()

	_, err := fetchMCPLibrary(context.Background(), redirect.URL, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "link-local")
}

// TestFetchMCPLibraryUsesGlobalProxy pins that catalog syncs honour the global proxy when
// it is enabled for API traffic. They used to follow only the environment proxy.
func TestFetchMCPLibraryUsesGlobalProxy(t *testing.T) {
	set := proxytest.NewSet(t)
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://127.0.0.1:" + set.Config.Port(), EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// A public IP literal: ValidateExternalURL resolves the host before any request.
	_, _ = fetchMCPLibrary(ctx, "https://203.0.113.10/mcp-library.json", false)
	proxytest.AssertRoute(t, set, proxytest.Route{Proxy: "config"}, "203.0.113.10:443", nil)
}

// TestSyncMCPLibraryDoesNotRetryPermanentErrors checks that a catalog answering
// malformed JSON or a 4xx fails on its first request with the same message.
func TestSyncMCPLibraryDoesNotRetryPermanentErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{name: "malformed JSON", status: http.StatusOK, body: "{", wantErr: "failed to unmarshal MCP library data"},
		{name: "HTTP 404", status: http.StatusNotFound, wantErr: "failed to download MCP library data: HTTP 404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			// The fetch fails before the store is used, so none is passed.
			_, err := SyncMCPLibrary(context.Background(), srv.URL, nil)
			require.ErrorContains(t, err, tc.wantErr)
			require.Equal(t, int32(1), hits.Load())
		})
	}
}

// TestSyncMCPLibrarySkipsEntriesThePublishAPIRejects checks that catalog
// entries failing the publish API's connection and auth checks are skipped
// while the valid ones sync.
func TestSyncMCPLibrarySkipsEntriesThePublishAPIRejects(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "servers.json")
	payload := `{"servers":[
		{"name":"Valid HTTP","connection_type":"http","connection_url":"https://a.example/mcp"},
		{"name":"Valid STDIO","connection_type":"stdio","stdio_config":{"command":"npx"},"auth_type":"headers"},
		{"name":"Unknown Type","connection_type":"openapi","connection_url":"https://b.example/mcp"},
		{"name":"No Type","connection_url":"https://c.example/mcp"},
		{"name":"HTTP Without URL","connection_type":"http"},
		{"name":"SSE Blank URL","connection_type":"sse","connection_url":"  "},
		{"name":"STDIO Without Command","connection_type":"stdio","stdio_config":{"args":["x"]}},
		{"name":"Unknown Auth","connection_type":"http","connection_url":"https://d.example/mcp","auth_type":"bogus"}
	]}`
	require.NoError(t, os.WriteFile(path, []byte(payload), 0o600))

	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	count, err := SyncMCPLibrary(ctx, "file://"+path, store)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	entries, _, err := store.GetMCPLibraryPaginated(ctx, configstore.MCPLibraryQueryParams{})
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}
	require.Equal(t, []string{"Valid HTTP", "Valid STDIO"}, names)
}

// TestMCPLibraryHoldsAPISavedURLToPublicAddresses: an MCP library URL saved
// through the API is fetched under the public-address rule it was accepted
// under, so a loopback host and a file:// URL are refused. The same server set
// in config.json still syncs.
func TestMCPLibraryHoldsAPISavedURLToPublicAddresses(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"servers":[{"name":"Local","connection_type":"http","connection_url":"https://a.example/mcp"}]}`))
	}))
	defer srv.Close()

	_, err := fetchMCPLibrary(ctx, srv.URL, true)
	require.ErrorContains(t, err, "non-public address")
	_, err = fetchMCPLibrary(ctx, "file://"+filepath.Join(t.TempDir(), "servers.json"), true)
	require.ErrorIs(t, err, datasheet.ErrFileURLNeedsConfigFile)
	require.Zero(t, hits.Load())

	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	// The exported one-shot syncs: SyncMCPLibraryPublicOnly applies the API rule,
	// SyncMCPLibrary the config.json rule.
	_, err = SyncMCPLibraryPublicOnly(ctx, "file://"+filepath.Join(t.TempDir(), "servers.json"), store)
	require.ErrorIs(t, err, datasheet.ErrFileURLNeedsConfigFile)
	count, err := SyncMCPLibrary(ctx, srv.URL, store)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, int32(1), hits.Load())
}

// TestCatalogCarriesURLRulesFromConfig: the catalog takes each URL's rule from
// its config at Init and on every update, and never applies the public-address
// rule to a built-in default URL.
func TestCatalogCarriesURLRulesFromConfig(t *testing.T) {
	dir := t.TempDir()
	pricingURL := "file://" + filepath.Join(dir, "pricing.json")
	paramsURL := "file://" + filepath.Join(dir, "params.json")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{}`), 0o600))
	mirror := "https://catalog.example/feed.json"
	disabled := MCPLibrarySyncDisabled

	liveStore, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(liveStore.Close)
	mc, err := Init(t.Context(), &Config{
		PricingURL: &pricingURL, ModelParametersURL: &paramsURL,
		MCPLibraryURL: &mirror, MCPLibraryURLPublicOnly: true, MCPLibrarySyncInterval: &disabled,
	}, nil, liveStore, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Cleanup() })
	gotURL, publicOnly := mc.getMCPLibraryURL()
	require.Equal(t, mirror, gotURL)
	require.True(t, publicOnly)
	require.False(t, mc.datasheet.URLPublicOnly())
	require.False(t, mc.datasheet.ModelParametersURLPublicOnly())

	// A cancelled context stops the sync that follows an update; the new rules
	// are already in place by then.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_ = mc.UpdateSyncConfig(cancelled, &Config{
		PricingURL: &mirror, PricingURLPublicOnly: true,
		ModelParametersURL: &mirror, ModelParametersURLPublicOnly: true,
		MCPLibraryURL: &mirror, MCPLibrarySyncInterval: &disabled,
	})
	_, publicOnly = mc.getMCPLibraryURL()
	require.False(t, publicOnly)
	require.True(t, mc.datasheet.URLPublicOnly())
	require.True(t, mc.datasheet.ModelParametersURLPublicOnly())

	// Unset URLs resolve to the built-in defaults, which keep the config.json rule.
	_ = mc.UpdateSyncConfig(cancelled, &Config{
		PricingURLPublicOnly: true, ModelParametersURLPublicOnly: true, MCPLibraryURLPublicOnly: true,
		MCPLibrarySyncInterval: &disabled,
	})
	_, publicOnly = mc.getMCPLibraryURL()
	require.False(t, publicOnly)
	require.False(t, mc.datasheet.URLPublicOnly())
	require.False(t, mc.datasheet.ModelParametersURLPublicOnly())
}

// communityMCPLibraryCatalogPath returns the path to the community catalog
// shipped in the repository. Tests run with the package directory as cwd.
func communityMCPLibraryCatalogPath(t *testing.T) string {
	t.Helper()
	rel := filepath.Join("..", "..", "community", "mcp-library", "servers.json")
	abs, err := filepath.Abs(rel)
	require.NoError(t, err)
	require.FileExists(t, abs, "community MCP library catalog must be present in the repo checkout")
	return abs
}

// TestCommunityMCPLibraryKeenableEntry pins the shipped Keenable catalog row so
// endpoint and header-auth metadata are not dropped by mistake.
func TestCommunityMCPLibraryKeenableEntry(t *testing.T) {
	t.Parallel()

	catalogPath := communityMCPLibraryCatalogPath(t)
	catalogURL := url.URL{Scheme: "file", Path: filepath.ToSlash(catalogPath)}
	entries, err := fetchMCPLibrary(context.Background(), catalogURL.String(), false)
	require.NoError(t, err)

	var matches []MCPLibraryEntry
	for _, entry := range entries {
		if entry.Name == "Keenable" {
			matches = append(matches, entry)
		}
	}
	require.Len(t, matches, 1, "community catalog must include exactly one Keenable entry")
	keenable := matches[0]

	require.Equal(t, schemas.MCPConnectionTypeHTTP, keenable.ConnectionType)
	require.Equal(t, "https://api.keenable.ai/mcp", keenable.ConnectionURL)
	require.Equal(t, schemas.MCPAuthTypeHeaders, keenable.AuthType)
	require.Equal(t, []string{"X-API-Key"}, keenable.RequiredHeaderKeys)
	require.Equal(t, "Search", keenable.Category)
	require.Equal(t, "Keenable", keenable.Publisher)
	require.Equal(t, "https://docs.keenable.ai/mcp-server", keenable.DocsURL)
	require.Equal(t, "https://github.com/keenableai.png", keenable.IconURL)
	require.Equal(t, []string{"keenable", "search", "web", "content-extraction", "research"}, keenable.Tags)
}
