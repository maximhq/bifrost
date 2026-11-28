package plugins

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/network"
)

var (
	ErrPluginNotFound = fmt.Errorf("plugin not found")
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

// fetchPlugin downloads a plugin from an allowlisted http(s) URL into memory, refusing a body
// over maxBytes. Every redirect target is checked against the allowlist too.
func fetchPlugin(pluginURL string, client *http.Client, maxBytes int64) ([]byte, error) {
	parsed, err := url.Parse(pluginURL)
	if err != nil {
		return nil, errPluginURLUnparsable
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("unsupported plugin URL scheme %q (only http/https allowed)", parsed.Scheme)
	}
	if err := CheckPluginURLAllowed(pluginURL); err != nil {
		return nil, err
	}
	client = withAllowlistedRedirects(client)

	req, err := http.NewRequest(http.MethodGet, pluginURL, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid plugin URL %q", RedactPluginURL(pluginURL))
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to download plugin: %w", requestFailure(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download plugin: HTTP %d", resp.StatusCode)
	}

	// net/http's Transport negotiates and transparently decompresses gzip on our behalf
	// here (no Accept-Encoding was set above), so body is already decompressed.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read plugin body: %w", err)
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("plugin at %q exceeds %d-byte limit", RedactPluginURL(pluginURL), maxBytes)
	}
	return body, nil
}

// DownloadPlugin downloads a plugin from a URL using client and returns the local file path
func DownloadPlugin(pluginURL string, extension string, client *http.Client) (string, error) {
	body, err := fetchPlugin(pluginURL, client, maxPluginDownloadBytes)
	if err != nil {
		return "", err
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

// isPluginURL reports whether a plugin source location is an http(s) URL, whatever the case of
// its scheme. Anything else is a local path.
func isPluginURL(location string) bool {
	for _, prefix := range [...]string{"http://", "https://"} {
		if len(location) >= len(prefix) && strings.EqualFold(location[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

// unparsablePluginURL stands in for an http(s) plugin URL that does not parse: no part of such
// a URL can be told apart from a credential.
const unparsablePluginURL = "<plugin URL that does not parse>"

// errPluginURLUnparsable is returned for a plugin URL that does not parse. It carries none of the
// parser's own message, which quotes pieces of the URL.
var errPluginURLUnparsable = errors.New("invalid plugin URL: it does not parse as a URL")

// RedactPluginURL returns a plugin source location safe to log or return in an error: an http(s)
// URL without its userinfo, query and fragment, any of which may hold a credential, a fixed
// placeholder for an http(s) URL that does not parse, and anything else, such as a local path,
// as given.
func RedactPluginURL(location string) string {
	if !isPluginURL(location) {
		return location
	}
	parsed, err := url.Parse(location)
	if err != nil {
		return unparsablePluginURL
	}
	parsed.User, parsed.RawQuery, parsed.ForceQuery, parsed.Fragment, parsed.RawFragment = nil, "", false, "", ""
	return parsed.String()
}

// requestFailure returns why a plugin download request failed without any URL text: the cause
// without the request URL net/http wraps around it, and a fixed message in place of a cause
// whose own text quotes a URL, as the one for a redirect target that does not parse does.
func requestFailure(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	if text := err.Error(); strings.Contains(text, "://") || strings.Contains(text, "Location header") {
		return errors.New("the request or a redirect it followed named a URL that cannot be used")
	}
	return err
}
