package plugins

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fakePluginBytes = "fake-plugin-binary-content"

// newPlainClient returns the plugin-download client with the SSRF guard swapped for a
// plain dialer (CheckRedirect/Timeout unchanged), for tests that exercise download
// mechanics (redirects, status handling, extensions) against a local httptest server -
// httptest binds to loopback, which the production dialer correctly refuses to reach.
// TestDownloadPlugin_BlocksSSRFToLoopback below verifies the guard is on by default.
func newPlainClient() *http.Client {
	client := NewPluginDownloadClient(nil)
	client.Transport = &http.Transport{
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	}
	return client
}

func TestDownloadPlugin_DirectDownload(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(fakePluginBytes))
	}))
	defer server.Close()

	path, err := DownloadPlugin(server.URL, ".so", newPlainClient())
	require.NoError(t, err)
	defer os.Remove(path)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, fakePluginBytes, string(data))
}

func TestDownloadPlugin_FollowsRedirect(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	// Final destination
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(fakePluginBytes))
	}))
	defer target.Close()

	// Redirect server (simulates GitHub → S3)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	path, err := DownloadPlugin(redirector.URL, ".so", newPlainClient())
	require.NoError(t, err)
	defer os.Remove(path)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, fakePluginBytes, string(data))
}

func TestDownloadPlugin_TooManyRedirects(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	// Server that always redirects to itself
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, server.URL, http.StatusFound)
	}))
	defer server.Close()

	_, err := DownloadPlugin(server.URL, ".so", newPlainClient())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too many redirects")
}

func TestDownloadPlugin_NonOKStatus(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	_, err := DownloadPlugin(server.URL, ".so", newPlainClient())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "404")
}

func TestDownloadPlugin_FileExtensionPreserved(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(fakePluginBytes))
	}))
	defer server.Close()

	path, err := DownloadPlugin(server.URL, ".so", newPlainClient())
	require.NoError(t, err)
	defer os.Remove(path)

	assert.Contains(t, path, ".so")
}

// TestDownloadPlugin_BlocksSSRFToLoopback verifies the production client (no allowlist)
// refuses a plugin URL pointing at a loopback address, since that's exactly the class of
// internal/metadata-endpoint target this guard exists to block.
func TestDownloadPlugin_BlocksSSRFToLoopback(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(fakePluginBytes))
	}))
	defer server.Close()

	_, err := DownloadPlugin(server.URL, ".so", NewPluginDownloadClient(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-public address")
}

// TestDownloadPlugin_RejectsNonHTTPScheme verifies non-http(s) schemes are rejected
// before any network call is made.
func TestDownloadPlugin_RejectsNonHTTPScheme(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	_, err := DownloadPlugin("file:///etc/passwd", ".so", NewPluginDownloadClient(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported plugin URL scheme")
}

// TestDownloadPlugin_AllowlistPermitsLoopbackWhenHostAllowlisted verifies that a plugin
// download to a private/loopback address succeeds once that exact host is allowlisted.
func TestDownloadPlugin_AllowlistPermitsLoopbackWhenHostAllowlisted(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(fakePluginBytes))
	}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	allow, err := network.NewAllowlist([]string{u.Hostname()})
	require.NoError(t, err)

	path, err := DownloadPlugin(server.URL, ".so", NewPluginDownloadClient(allow))
	require.NoError(t, err)
	defer os.Remove(path)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, fakePluginBytes, string(data))
}

// TestDownloadPlugin_AllowlistDoesNotPermitDifferentPrivateHost verifies the allowlist is
// host-specific - allowlisting a different private address does not open up all private
// targets.
func TestDownloadPlugin_AllowlistDoesNotPermitDifferentPrivateHost(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(fakePluginBytes))
	}))
	defer server.Close()

	allow, err := network.NewAllowlist([]string{"10.99.99.99"})
	require.NoError(t, err)

	_, err = DownloadPlugin(server.URL, ".so", NewPluginDownloadClient(allow))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-public address")
}

// TestProxiedPluginDownloadClientHonoursGlobalProxy pins that plugin downloads honour the
// global proxy for API traffic, keeping the SSRF policy: a public host goes through the
// proxy, an allowlisted private host too, and a non-allowlisted private host is refused
// before anything reaches the proxy.
func TestProxiedPluginDownloadClientHonoursGlobalProxy(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	set := proxytest.NewSet(t)
	factory := network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled:      true,
		Type:         network.GlobalProxyTypeHTTP,
		URL:          "http://127.0.0.1:" + set.Config.Port(),
		EnableForAPI: true,
	}, nil)
	allow, err := network.NewAllowlist([]string{"10.0.0.7"})
	require.NoError(t, err)
	client := NewProxiedPluginDownloadClient(allow, factory)

	for _, tt := range []struct {
		url     string
		want    proxytest.Route
		target  string
		refused bool
	}{
		{url: "https://203.0.113.10/plugin.so", want: proxytest.Route{Proxy: "config"}, target: "203.0.113.10:443"},
		{url: "https://10.0.0.7/plugin.so", want: proxytest.Route{Proxy: "config"}, target: "10.0.0.7:443"},
		{url: "https://10.0.0.5/plugin.so", refused: true},
	} {
		set.Reset()
		resp, err := client.Get(tt.url)
		if err == nil {
			resp.Body.Close()
		}
		if tt.refused {
			require.Error(t, err)
			assert.Contains(t, err.Error(), "non-public address")
			proxytest.AssertRoute(t, set, proxytest.Direct, "", nil)
			continue
		}
		proxytest.AssertRoute(t, set, tt.want, tt.target, nil)
	}
}

// TestPluginURLErrorsCarryNoCredentials pins that no error from downloading a plugin, and no
// redacted form of its URL, carries the URL's userinfo, query or fragment, which may hold a token.
func TestPluginURLErrorsCarryNoCredentials(t *testing.T) {
	t.Setenv(PluginURLAllowlistEnv, "*")
	assert.Equal(t, "https://plugins.example/dir/plugin.star", RedactPluginURL("https://user:hunter2@plugins.example/dir/plugin.star?token=hunter2#hunter2"))
	assert.Equal(t, "/opt/plugins/plugin.star", RedactPluginURL("/opt/plugins/plugin.star"), "a local path is returned as is")
	assert.NotContains(t, RedactPluginURL("https://user:hunter2@plugins.example/%zz?token=hunter2"), "hunter2", "a URL that does not parse")
	assert.Equal(t, "https://plugins.example/dir/plugin.star", RedactPluginURL("HTTPS://user:hunter2@plugins.example/dir/plugin.star?token=hunter2"), "a scheme in upper case")
	slashed := RedactPluginURL("https://user:hunt/er2@plugins.example/plugin.star")
	assert.NotContains(t, slashed, "hunt", "a password with a slash, which does not parse")
	assert.NotContains(t, slashed, "er2", "a password with a slash, which does not parse")

	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, 64))
	}))
	defer big.Close()
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()
	script := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(loaderTestScript))
	}))
	defer script.Close()
	redirectTo := func(location string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
		}))
	}
	redirecting, relative := redirectTo("http://user:hunter2@%zz/next?token=hunter2"), redirectTo("/%zz?token=hunter2")
	defer redirecting.Close()
	defer relative.Close()
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	withToken := func(base string) string {
		return strings.Replace(base, "http://", "http://user:hunter2@", 1) + "/plugin.star?token=hunter2"
	}
	// Each failure keeps the part of its cause that says what went wrong, and none of the URL's
	// secrets, whichever piece of the URL the cause would quote.
	for name, tc := range map[string]struct {
		fetch func() error
		want  string
	}{
		"body over the limit": {func() error { _, err := fetchPlugin(withToken(big.URL), newPlainClient(), 8); return err }, "exceeds 8-byte limit"},
		"server unreachable":  {func() error { _, err := fetchPlugin(withToken(closed.URL), newPlainClient(), 8); return err }, "connection refused"},
		"URL does not parse": {func() error {
			_, err := fetchPlugin("http://user:hunter2@host/%zz?token=hunter2", newPlainClient(), 8)
			return err
		}, "invalid plugin URL"},
		"password with a slash": {func() error {
			_, err := fetchPlugin("http://user:hunter2/hunter2@host/plugin.star", newPlainClient(), 8)
			return err
		}, "invalid plugin URL"},
		"redirect that does not parse": {func() error {
			_, err := fetchPlugin(withToken(redirecting.URL), newPlainClient(), 8)
			return err
		}, "failed to download plugin"},
		"relative redirect that does not parse": {func() error {
			_, err := fetchPlugin(withToken(relative.URL), newPlainClient(), 8)
			return err
		}, "failed to download plugin"},
		"request times out": {func() error {
			client := newPlainClient()
			client.Timeout = 50 * time.Millisecond
			_, err := fetchPlugin(withToken(slow.URL), client, 8)
			return err
		}, "Client.Timeout exceeded"},
		"sha256 mismatch": {func() error {
			path, pin := withToken(script.URL), strings.Repeat("0", 64)
			_, err := NewStarlarkPluginLoader(newPlainClient()).Load(StarlarkPluginConfig{Name: "pinned", Path: &path, SHA256: &pin})
			return err
		}, "does not match its sha256"},
		"upper case scheme, sha256 mismatch": {func() error {
			path, pin := strings.Replace(withToken(script.URL), "http://", "HTTP://", 1), strings.Repeat("0", 64)
			_, err := NewStarlarkPluginLoader(newPlainClient()).Load(StarlarkPluginConfig{Name: "pinned", Path: &path, SHA256: &pin})
			return err
		}, "does not match its sha256"},
	} {
		err := tc.fetch()
		require.Error(t, err, name)
		assert.ErrorContains(t, err, tc.want, name)
		assert.NotContains(t, err.Error(), "hunter2", name)
		assert.NotContains(t, err.Error(), "%zz", name)
	}
}
