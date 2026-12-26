package plugins

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/maximhq/bifrost/core/network"
)

var (
	ErrPluginNotFound = fmt.Errorf("plugin not found")

	// ErrPluginUnusable is a plugin that was downloaded but that this process cannot load: it is not a
	// plugin, was built for another version, or is loaded already, since Go never loads a plugin a second
	// time. Downloading the same plugin again does not help; a changed plugin or a restart does.
	ErrPluginUnusable = fmt.Errorf("the downloaded plugin cannot be loaded into this process")
)

// maxPluginDownloadBytes bounds how much a plugin download response body can be, so a
// malicious or misbehaving server can't exhaust memory with an unbounded response. Sized
// generously above typical -buildmode=plugin .so sizes (which bundle their dependencies).
const maxPluginDownloadBytes int64 = 200 * 1024 * 1024

// NewPluginDownloadClient builds the SSRF-hardened HTTP client used to download plugin
// binaries, the same way as core/providers/utils.FetchAndEncodeURL: only http/https schemes
// are accepted, and the dialer rejects connections to loopback, private, CGNAT, link-local,
// and unspecified addresses (including IPv4 targets smuggled inside IPv6 transition
// addresses). The IP check runs at dial time, not just at lookup time, so DNS rebinding does
// not bypass it. Redirect targets get the same treatment.
//
// allow is an optional operator-configured allowlist of internal hosts/CIDRs permitted to
// bypass the default private-network block (see ServerConfig.PluginDownloadPrivateAllowlist);
// pass nil for the fully locked-down default.
func NewPluginDownloadClient(allow *network.Allowlist) *http.Client {
	return NewProxiedPluginDownloadClient(allow, nil)
}

// NewProxiedPluginDownloadClient is NewPluginDownloadClient that also honours the global
// proxy for API traffic when factory is non-nil, under the same SSRF policy and
// allowlist (see network.PolicyTransport).
func NewProxiedPluginDownloadClient(allow *network.Allowlist, factory *network.HTTPClientFactory) *http.Client {
	var transport http.RoundTripper = &http.Transport{
		DialContext: network.SSRFSafeDialContextWithAllowlist(10*time.Second, allow),
	}
	if factory != nil {
		transport = factory.PolicyTransport(network.ClientPurposeAPI, network.SSRFPolicyWithDialTimeout(10*time.Second, allow))
	}
	return &http.Client{
		Timeout:   120 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("blocked redirect to unsupported scheme %q", req.URL.Scheme)
			}
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects downloading plugin")
			}
			return nil
		},
	}
}

// DownloadPlugin downloads a plugin from a URL using client and returns the local file path. No error names
// the URL, which can be a signed one.
func DownloadPlugin(pluginURL string, extension string, client *http.Client) (string, error) {
	parsed, err := url.Parse(pluginURL)
	if err != nil {
		return "", fmt.Errorf("invalid plugin URL: %w", network.WithoutURL(err))
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("unsupported plugin URL scheme %q (only http/https allowed)", parsed.Scheme)
	}
	if err := CheckPluginURLAllowed(pluginURL); err != nil {
		return "", err
	}
	client = withAllowlistedRedirects(client)

	req, err := http.NewRequest(http.MethodGet, pluginURL, nil)
	if err != nil {
		return "", fmt.Errorf("invalid plugin URL: %w", network.WithoutURL(err))
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to download plugin: %w", network.WithoutURL(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to download plugin: HTTP %d", resp.StatusCode)
	}

	// net/http's Transport negotiates and transparently decompresses gzip on our behalf
	// here (no Accept-Encoding was set above), so body is already decompressed.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPluginDownloadBytes+1))
	if err != nil {
		return "", fmt.Errorf("failed to read plugin body: %w", err)
	}
	if int64(len(body)) > maxPluginDownloadBytes {
		return "", fmt.Errorf("the plugin exceeds the %d-byte limit", maxPluginDownloadBytes)
	}

	// Create a unique temporary file for the plugin
	tempFile, err := os.CreateTemp(os.TempDir(), "bifrost-plugin-*"+extension)
	if err != nil {
		return "", fmt.Errorf("failed to create temporary file: %w", err)
	}
	tempPath := tempFile.Name()

	// Write the downloaded body to the temporary file
	_, err = tempFile.Write(body)
	if err != nil {
		tempFile.Close()
		os.Remove(tempPath)
		return "", fmt.Errorf("failed to write plugin to temporary file: %w", err)
	}

	// Close the file
	err = tempFile.Close()
	if err != nil {
		os.Remove(tempPath)
		return "", fmt.Errorf("failed to close temporary file: %w", err)
	}

	// Set file permissions to be executable (for .so files)
	if extension == ".so" {
		err = os.Chmod(tempPath, 0755)
		if err != nil {
			os.Remove(tempPath)
			return "", fmt.Errorf("failed to set executable permissions on plugin: %w", err)
		}
	}

	return tempPath, nil
}
