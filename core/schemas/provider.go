// Package schemas defines the core schemas and types used by the Bifrost system.
package schemas

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	DefaultMaxRetries                 = 0
	DefaultRetryBackoffInitial        = 500 * time.Millisecond
	DefaultRetryBackoffMax            = 5 * time.Second
	DefaultRequestTimeoutInSeconds    = 300
	DefaultMaxConnDurationInSeconds   = 300 // 5 minutes — forces connection recycling to prevent stale connections from NAT/LB silent drops
	DefaultBufferSize                 = 5000
	DefaultConcurrency                = 1000
	DefaultStreamBufferSize           = 256
	DefaultStreamIdleTimeoutInSeconds = 120 // Idle timeout per stream chunk — if no data for this many seconds, bifrost closes the connection
	DefaultKeepAliveTimeoutInSeconds  = 30  // Idle keep-alive for pooled connections — how long an idle connection is kept for reuse before being closed
	DefaultMaxConnsPerHost            = 5000
	MaxConnsPerHostUpperBound         = 10000
	DefaultMaxIdleConnsPerHost        = 40
	// HTTP2PingIntervalUpperBoundSeconds matches the sibling *_in_seconds fields
	// on NetworkConfig (StreamIdleTimeoutInSeconds, KeepAliveTimeoutInSeconds),
	// which cap at 3600 in config.schema.json — a sensible range for this field
	// and, incidentally, nowhere near where the * time.Second conversion in the
	// Bedrock transport could overflow int64 (math.MaxInt64 / time.Second).
	HTTP2PingIntervalUpperBoundSeconds = 3600
)

// Pre-defined errors for provider operations
const (
	ErrProviderRequestTimedOut      = "request timed out (default is 300 seconds). You can increase it by setting the default_request_timeout_in_seconds in the network_config or in UI - Providers > Provider Name > Network Config."
	ErrRequestCancelled             = "request cancelled by caller"
	ErrStreamFirstTokenTimeout      = "TTFT timeout: stream produced no first token before the deadline"
	FirstTokenTimeoutErrorCode      = "ttft_timeout"
	ErrRequestBodyConversion        = "failed to convert bifrost request to the expected provider request body"
	ErrProviderRequestMarshal       = "failed to marshal request body to JSON"
	ErrProviderCreateRequest        = "failed to create HTTP request to provider API"
	ErrProviderDoRequest            = "failed to execute HTTP request to provider API"
	ErrProviderNetworkError         = "network error occurred while connecting to provider API (DNS lookup, connection refused, etc.)"
	ErrProviderResponseDecode       = "failed to decode response body from provider API"
	ErrProviderResponseUnmarshal    = "failed to unmarshal response from provider API"
	ErrProviderResponseEmpty        = "empty response received from provider"
	ErrProviderResponseHTML         = "HTML response received from provider"
	ErrProviderRawRequestUnmarshal  = "failed to unmarshal raw request from provider API"
	ErrProviderRawResponseUnmarshal = "failed to unmarshal raw response from provider API"
	ErrProviderResponseDecompress   = "failed to decompress provider's response"
	ErrProviderStreamTruncated      = "provider closed the stream before sending a completion marker (upstream connection ended mid-stream)"
)

// NetworkConfig represents the network configuration for provider connections.
// ExtraHeaders is automatically copied during provider initialization to prevent data races.
//
// RetryBackoffInitial and RetryBackoffMax are stored internally as time.Duration (nanoseconds).
// They accept two JSON formats for backward compatibility:
//   - Duration string: "500ms", "5s", "1m" — parsed via time.ParseDuration (preferred)
//   - Integer: treated as milliseconds (legacy format, e.g. 500 means 500ms)
type NetworkConfig struct {
	// BaseURL is supported for OpenAI, Anthropic, Cohere, Mistral, and Ollama providers (required for Ollama).
	// Bedrock uses only its host, as the bedrock-runtime host for all inference.
	BaseURL                        string               `json:"base_url,omitempty"`                       // Base URL for the provider (optional)
	ExtraHeaders                   map[string]SecretVar `json:"extra_headers,omitempty"`                  // Additional headers to include in requests (optional; values support env.* and vault.* references)
	DefaultRequestTimeoutInSeconds int                  `json:"default_request_timeout_in_seconds"`       // Default timeout for requests
	MaxRetries                     int                  `json:"max_retries"`                              // Maximum number of retries
	RetryBackoffInitial            time.Duration        `json:"retry_backoff_initial"`                    // Initial backoff duration (stored as nanoseconds, JSON as milliseconds)
	RetryBackoffMax                time.Duration        `json:"retry_backoff_max"`                        // Maximum backoff duration (stored as nanoseconds, JSON as milliseconds)
	InsecureSkipVerify             bool                 `json:"insecure_skip_verify,omitempty"`           // Disables TLS certificate verification for provider connections
	CACertPEM                      *SecretVar           `json:"ca_cert_pem,omitempty"`                    // PEM-encoded CA certificate to trust for provider endpoint connections (supports env.*)
	StreamIdleTimeoutInSeconds     int                  `json:"stream_idle_timeout_in_seconds,omitempty"` // Idle timeout per stream chunk (0 = use default 60s)
	KeepAliveTimeoutInSeconds      int                  `json:"keep_alive_timeout_in_seconds,omitempty"`  // Idle keep-alive for pooled connections; set below the upstream server's keep-alive to avoid reusing connections it has already closed. Default: 30s
	MaxConnsPerHost                int                  `json:"max_conns_per_host,omitempty"`             // Max TCP connections per provider host (default: 5000)
	EnforceHTTP2                   bool                 `json:"enforce_http2,omitempty"`                  // Force HTTP/2 on provider connections (relevant for net/http-based providers like Bedrock)
	HTTP2PingIntervalInSeconds     int                  `json:"http2_ping_interval_in_seconds,omitempty"` // Seconds of stream idle before an HTTP/2 keepalive PING (0 = disabled; only when enforce_http2)
	BetaHeaderOverrides            map[string]bool      `json:"beta_header_overrides,omitempty"`          // Override default beta header support per provider (keys are prefixes like "redact-thinking-")
	AllowPrivateNetwork            bool                 `json:"allow_private_network,omitempty"`          // Allow connections to RFC 1918 private IPs (for k8s pods, LAN deployments). Link-local (169.254.x.x) is always blocked.
}

// UnmarshalJSON customizes JSON unmarshaling for NetworkConfig.
//
// RetryBackoffInitial and RetryBackoffMax accept two formats:
//   - Duration string (preferred): "500ms", "5s", "1m" — parsed via time.ParseDuration
//   - Integer (legacy): treated as milliseconds for backward compatibility
//     (e.g. 500 → 500ms, matching the original behavior)
func (nc *NetworkConfig) UnmarshalJSON(data []byte) error {
	// Use an alias type to avoid infinite recursion
	type NetworkConfigAlias struct {
		BaseURL                        string               `json:"base_url,omitempty"`
		ExtraHeaders                   map[string]SecretVar `json:"extra_headers,omitempty"`
		DefaultRequestTimeoutInSeconds int                  `json:"default_request_timeout_in_seconds"`
		MaxRetries                     int                  `json:"max_retries"`
		RetryBackoffInitial            json.RawMessage      `json:"retry_backoff_initial"` // string ("500ms") or int (milliseconds)
		RetryBackoffMax                json.RawMessage      `json:"retry_backoff_max"`     // string ("5s") or int (milliseconds)
		InsecureSkipVerify             bool                 `json:"insecure_skip_verify,omitempty"`
		CACertPEM                      *SecretVar           `json:"ca_cert_pem,omitempty"`
		StreamIdleTimeoutInSeconds     int                  `json:"stream_idle_timeout_in_seconds,omitempty"`
		KeepAliveTimeoutInSeconds      int                  `json:"keep_alive_timeout_in_seconds,omitempty"`
		MaxConnsPerHost                int                  `json:"max_conns_per_host,omitempty"`
		EnforceHTTP2                   bool                 `json:"enforce_http2,omitempty"`
		HTTP2PingIntervalInSeconds     int                  `json:"http2_ping_interval_in_seconds,omitempty"`
		BetaHeaderOverrides            map[string]bool      `json:"beta_header_overrides,omitempty"`
		AllowPrivateNetwork            bool                 `json:"allow_private_network,omitempty"`
	}

	var alias NetworkConfigAlias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}

	// Copy all non-duration fields
	nc.BaseURL = alias.BaseURL
	nc.ExtraHeaders = alias.ExtraHeaders
	nc.DefaultRequestTimeoutInSeconds = alias.DefaultRequestTimeoutInSeconds
	nc.MaxRetries = alias.MaxRetries
	nc.InsecureSkipVerify = alias.InsecureSkipVerify
	nc.CACertPEM = alias.CACertPEM
	nc.StreamIdleTimeoutInSeconds = alias.StreamIdleTimeoutInSeconds
	nc.KeepAliveTimeoutInSeconds = alias.KeepAliveTimeoutInSeconds
	nc.MaxConnsPerHost = alias.MaxConnsPerHost
	nc.EnforceHTTP2 = alias.EnforceHTTP2
	nc.HTTP2PingIntervalInSeconds = alias.HTTP2PingIntervalInSeconds
	nc.BetaHeaderOverrides = alias.BetaHeaderOverrides
	nc.AllowPrivateNetwork = alias.AllowPrivateNetwork

	// Parse RetryBackoffInitial: string → ParseDuration, integer → milliseconds (legacy)
	if len(alias.RetryBackoffInitial) > 0 && string(alias.RetryBackoffInitial) != "null" {
		dur, err := parseNetworkBackoffDuration(alias.RetryBackoffInitial, "retry_backoff_initial")
		if err != nil {
			return err
		}
		if dur > 0 {
			nc.RetryBackoffInitial = dur
		}
	}

	// Parse RetryBackoffMax: string → ParseDuration, integer → milliseconds (legacy)
	if len(alias.RetryBackoffMax) > 0 && string(alias.RetryBackoffMax) != "null" {
		dur, err := parseNetworkBackoffDuration(alias.RetryBackoffMax, "retry_backoff_max")
		if err != nil {
			return err
		}
		if dur > 0 {
			nc.RetryBackoffMax = dur
		}
	}

	return nil
}

// parseNetworkBackoffDuration parses a retry backoff JSON value.
// Strings are parsed via time.ParseDuration.
// Integers are treated as milliseconds for backward compatibility with the
// original NetworkConfig JSON format.
func parseNetworkBackoffDuration(data json.RawMessage, fieldName string) (time.Duration, error) {
	if len(data) == 0 || string(data) == "null" {
		return 0, nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return 0, err
		}
		dur, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("invalid %s %q: use a Go duration string like \"500ms\", \"5s\", \"1m\"", fieldName, s)
		}
		return dur, nil
	}
	// Integer: milliseconds (original legacy format)
	var ms int64
	if err := json.Unmarshal(data, &ms); err != nil {
		return 0, fmt.Errorf("invalid %s: expected a duration string (e.g. \"500ms\") or integer milliseconds: %w", fieldName, err)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// extraHeadersAsStrings serializes header values the way CACertPEM is: an env.* or
// vault.* reference stays a reference and a literal stays literal. This keeps the
// stored and API shape a plain string map, so existing config.json files and DB rows
// load unchanged and a resolved secret never leaves the process.
func extraHeadersAsStrings(headers map[string]SecretVar) map[string]string {
	if headers == nil {
		return nil
	}
	out := make(map[string]string, len(headers))
	for name, value := range headers {
		out[name] = SecretVarAsString(&value)
	}
	return out
}

// MarshalJSON customizes JSON marshaling for NetworkConfig.
// RetryBackoffInitial and RetryBackoffMax are converted from time.Duration (nanoseconds)
// to milliseconds (integers) in JSON.
func (nc NetworkConfig) MarshalJSON() ([]byte, error) {
	// Use an alias type to avoid infinite recursion
	type NetworkConfigAlias struct {
		BaseURL                        string            `json:"base_url,omitempty"`
		ExtraHeaders                   map[string]string `json:"extra_headers,omitempty"`
		DefaultRequestTimeoutInSeconds int               `json:"default_request_timeout_in_seconds"`
		MaxRetries                     int               `json:"max_retries"`
		RetryBackoffInitial            int64             `json:"retry_backoff_initial"` // milliseconds in JSON
		RetryBackoffMax                int64             `json:"retry_backoff_max"`     // milliseconds in JSON
		InsecureSkipVerify             bool              `json:"insecure_skip_verify,omitempty"`
		CACertPEM                      string            `json:"ca_cert_pem,omitempty"`
		StreamIdleTimeoutInSeconds     int               `json:"stream_idle_timeout_in_seconds,omitempty"`
		KeepAliveTimeoutInSeconds      int               `json:"keep_alive_timeout_in_seconds,omitempty"`
		MaxConnsPerHost                int               `json:"max_conns_per_host,omitempty"`
		EnforceHTTP2                   bool              `json:"enforce_http2,omitempty"`
		HTTP2PingIntervalInSeconds     int               `json:"http2_ping_interval_in_seconds,omitempty"`
		BetaHeaderOverrides            map[string]bool   `json:"beta_header_overrides,omitempty"`
		AllowPrivateNetwork            bool              `json:"allow_private_network,omitempty"`
	}

	alias := NetworkConfigAlias{
		BaseURL:                        nc.BaseURL,
		ExtraHeaders:                   extraHeadersAsStrings(nc.ExtraHeaders),
		DefaultRequestTimeoutInSeconds: nc.DefaultRequestTimeoutInSeconds,
		MaxRetries:                     nc.MaxRetries,
		// Convert time.Duration (nanoseconds) to milliseconds
		RetryBackoffInitial:        int64(nc.RetryBackoffInitial / time.Millisecond),
		RetryBackoffMax:            int64(nc.RetryBackoffMax / time.Millisecond),
		InsecureSkipVerify:         nc.InsecureSkipVerify,
		StreamIdleTimeoutInSeconds: nc.StreamIdleTimeoutInSeconds,
		KeepAliveTimeoutInSeconds:  nc.KeepAliveTimeoutInSeconds,
		MaxConnsPerHost:            nc.MaxConnsPerHost,
		EnforceHTTP2:               nc.EnforceHTTP2,
		HTTP2PingIntervalInSeconds: nc.HTTP2PingIntervalInSeconds,
		BetaHeaderOverrides:        nc.BetaHeaderOverrides,
		AllowPrivateNetwork:        nc.AllowPrivateNetwork,
	}
	if nc.CACertPEM != nil {
		alias.CACertPEM = SecretVarAsString(nc.CACertPEM)
	}

	return json.Marshal(alias)
}

// Redacted returns a redacted copy of the network configuration with CACertPEM and
// every ExtraHeaders value masked. Header values are masked regardless of name, since
// operators put client secrets and bearer tokens under arbitrary names, and fully
// rather than prefix/suffix, since a short credential would otherwise expose most of
// itself. env/vault headers keep their reference, which is what serializes.
func (nc *NetworkConfig) Redacted() *NetworkConfig {
	if nc == nil {
		return nil
	}
	redacted := *nc
	if nc.CACertPEM != nil && nc.CACertPEM.IsSet() {
		redacted.CACertPEM = nc.CACertPEM.Redacted()
	}
	if nc.ExtraHeaders != nil {
		redacted.ExtraHeaders = make(map[string]SecretVar, len(nc.ExtraHeaders))
		for name, value := range nc.ExtraHeaders {
			redacted.ExtraHeaders[name] = *value.FullyRedacted()
		}
	}
	return &redacted
}

// RestoreRedactedExtraHeaders returns incoming with every masked literal value replaced by
// the stored value of the same header name, so saving a form that echoed the redacted
// config keeps the real secrets. Edited values and env/vault references are kept as sent.
// A masked value with no stored header of that name (a new or renamed header) is an
// error, since saving it would send the mask upstream as the header value.
func RestoreRedactedExtraHeaders(incoming, stored map[string]SecretVar) (map[string]SecretVar, error) {
	if incoming == nil {
		return nil, nil
	}
	restored := make(map[string]SecretVar, len(incoming))
	var unrestorable []string
	for name, value := range incoming {
		// Only the exact FullyRedacted placeholder counts; a literal like "*" is a real value.
		if !value.IsFromSecret() && strings.EqualFold(value.GetValue(), "<REDACTED>") {
			storedValue, ok := stored[name]
			if !ok {
				unrestorable = append(unrestorable, name)
				continue
			}
			restored[name] = storedValue
			continue
		}
		restored[name] = value
	}
	if len(unrestorable) > 0 {
		slices.Sort(unrestorable)
		return nil, fmt.Errorf("masked value for extra header %s cannot be restored because no stored header has that name; re-enter the value", strings.Join(unrestorable, ", "))
	}
	return restored, nil
}

// DefaultNetworkConfig is the default network configuration for provider connections.
var DefaultNetworkConfig = NetworkConfig{
	DefaultRequestTimeoutInSeconds: DefaultRequestTimeoutInSeconds,
	MaxRetries:                     DefaultMaxRetries,
	RetryBackoffInitial:            DefaultRetryBackoffInitial,
	RetryBackoffMax:                DefaultRetryBackoffMax,
	StreamIdleTimeoutInSeconds:     DefaultStreamIdleTimeoutInSeconds,
	KeepAliveTimeoutInSeconds:      DefaultKeepAliveTimeoutInSeconds,
	MaxConnsPerHost:                DefaultMaxConnsPerHost,
}

// ConcurrencyAndBufferSize represents configuration for concurrent operations and buffer sizes.
type ConcurrencyAndBufferSize struct {
	Concurrency int `json:"concurrency"` // Number of concurrent operations. Also used as the initial pool size for the provider reponses.
	BufferSize  int `json:"buffer_size"` // Size of the buffer
}

// DefaultConcurrencyAndBufferSize is the default concurrency and buffer size for provider operations.
var DefaultConcurrencyAndBufferSize = ConcurrencyAndBufferSize{
	Concurrency: DefaultConcurrency,
	BufferSize:  DefaultBufferSize,
}

// ProxyType defines the type of proxy to use for connections.
type ProxyType string

const (
	// NoProxy indicates no proxy should be used
	NoProxy ProxyType = "none"
	// HTTPProxy indicates an HTTP proxy should be used
	HTTPProxy ProxyType = "http"
	// Socks5Proxy indicates a SOCKS5 proxy should be used
	Socks5Proxy ProxyType = "socks5"
	// EnvProxy indicates the proxy should be read from environment variables
	EnvProxy ProxyType = "environment"
	// PoolProxy spreads requests over Exits, each exit being one egress address (see ProxyConfig.Exits).
	PoolProxy ProxyType = "pool"
)

// ProxyConfig holds the configuration for proxy settings.
type ProxyConfig struct {
	Type      ProxyType  `json:"type"`        // Type of proxy to use
	URL       *SecretVar `json:"url"`         // URL of the proxy server (supports env.*)
	Username  *SecretVar `json:"username"`    // Username for proxy authentication (supports env.*)
	Password  *SecretVar `json:"password"`    // Password for proxy authentication (supports env.*)
	CACertPEM *SecretVar `json:"ca_cert_pem"` // PEM-encoded CA certificate to trust for TLS connections through the proxy, and for the proxy itself when its URL is https:// (supports env.*)

	// Strategy and Exits apply when Type is "pool". Each exit is a complete proxy of its own
	// (its type, URL, credentials and CA), so an exit can be another machine's proxy, or
	// "none" for the address Bifrost itself runs on. Requests are spread over the exits, and
	// every exit has its own connections, so a request leaves from exactly one exit's address.
	Strategy PoolStrategy `json:"strategy,omitempty"`
	Exits    []PoolExit   `json:"exits,omitempty"`

	// NoProxy is a comma-separated list of hosts that connect directly instead of
	// through the proxy (".example.com" for a domain and its subdomains, "*.example.com"
	// for subdomains only, "*" for everything). Runtime-only: it is filled in when a
	// provider inherits the global proxy, whose no_proxy list it carries, and is never
	// serialized with the provider's own config.
	NoProxy string `json:"-"`

	// SkipTLSVerify skips verifying the proxy's certificate for an https:// proxy URL
	// (and, like the global setting it comes from, every TLS session through the
	// proxy). Runtime-only: it is filled in when a provider inherits a global proxy
	// with skip_tls_verify on, and is never serialized with the provider's own config.
	SkipTLSVerify bool `json:"-"`
}

// PoolExit is one exit of a pool proxy (see ProxyConfig.Exits). It has the fields of a
// ProxyConfig but not Strategy or Exits, so a pool cannot nest inside a pool. Its type must
// still be none, http, socks5 or environment, which ValidatePool checks. It is a type of its
// own, rather than a ProxyConfig, because a self-referencing config type cannot be walked by
// the config schema sync check.
type PoolExit struct {
	Type      ProxyType  `json:"type"`
	URL       *SecretVar `json:"url"`
	Username  *SecretVar `json:"username"`
	Password  *SecretVar `json:"password"`
	CACertPEM *SecretVar `json:"ca_cert_pem"`
}

// Proxy returns the exit as the proxy it sets up.
func (e PoolExit) Proxy() *ProxyConfig {
	return &ProxyConfig{Type: e.Type, URL: e.URL, Username: e.Username, Password: e.Password, CACertPEM: e.CACertPEM}
}

// Redacted returns the exit with its secrets masked, as ProxyConfig.Redacted does.
func (e PoolExit) Redacted() PoolExit {
	redacted := e.Proxy().Redacted()
	return PoolExit{Type: redacted.Type, URL: redacted.URL, Username: redacted.Username, Password: redacted.Password, CACertPEM: redacted.CACertPEM}
}

// PoolStrategy chooses the exit a pool request leaves through.
type PoolStrategy string

const (
	// PoolRoundRobin sends each request, and each retry, through the next exit in turn. It is the default.
	PoolRoundRobin PoolStrategy = "round_robin"
	// PoolSessionSticky sends every request of one session through the same exit, chosen by
	// hashing the session id. Requests without a session id round-robin.
	PoolSessionSticky PoolStrategy = "session_sticky"
)

// ValidatePool reports whether a pool proxy can be used: a known strategy, at least one
// exit, and every exit a direct, http, socks5 or environment proxy (never a pool). Other
// proxy types pass.
func (pc *ProxyConfig) ValidatePool() error {
	if pc == nil || pc.Type != PoolProxy {
		return nil
	}
	switch pc.Strategy {
	case "", PoolRoundRobin, PoolSessionSticky:
	default:
		return fmt.Errorf("invalid proxy configuration: unknown pool strategy %q (use %q or %q)", pc.Strategy, PoolRoundRobin, PoolSessionSticky)
	}
	// Requests leave only through the exits, so connection fields on the pool itself would be
	// stored but never used.
	if pc.URL.IsSet() || pc.Username.IsSet() || pc.Password.IsSet() || pc.CACertPEM.IsSet() {
		return fmt.Errorf("invalid proxy configuration: a pool proxy takes url, username, password and ca_cert_pem on its exits, not on the pool")
	}
	if len(pc.Exits) == 0 {
		return fmt.Errorf("invalid proxy configuration: a pool proxy needs at least one exit")
	}
	for i := range pc.Exits {
		switch pc.Exits[i].Type {
		case NoProxy, HTTPProxy, Socks5Proxy, EnvProxy:
		default:
			return fmt.Errorf("invalid proxy configuration: pool exit %d has type %q; exits must be none, http, socks5 or environment", i, pc.Exits[i].Type)
		}
	}
	return nil
}

// MarshalForStorage serializes proxy settings for persistence (e.g. proxy_config_json).
// SecretVar fields are stored as plain strings (env.* token or literal). For HTTP API responses
// use json.Marshal on *ProxyConfig so clients receive value/env_var/from_env objects.
func (pc *ProxyConfig) MarshalForStorage() ([]byte, error) {
	if pc == nil {
		return []byte("null"), nil
	}
	return json.Marshal(pc.storageView())
}

// proxyConfigStorage is the persisted shape of a ProxyConfig; exits nest the same shape.
type proxyConfigStorage struct {
	Type      ProxyType            `json:"type"`
	URL       string               `json:"url,omitempty"`
	Username  string               `json:"username,omitempty"`
	Password  string               `json:"password,omitempty"`
	CACertPEM string               `json:"ca_cert_pem,omitempty"`
	Strategy  PoolStrategy         `json:"strategy,omitempty"`
	Exits     []proxyConfigStorage `json:"exits,omitempty"`
}

func (pc *ProxyConfig) storageView() proxyConfigStorage {
	view := proxyConfigStorage{Type: pc.Type, Strategy: pc.Strategy}
	if pc.URL != nil {
		view.URL = SecretVarAsString(pc.URL)
	}
	if pc.Username != nil {
		view.Username = SecretVarAsString(pc.Username)
	}
	if pc.Password != nil {
		view.Password = SecretVarAsString(pc.Password)
	}
	if pc.CACertPEM != nil {
		view.CACertPEM = SecretVarAsString(pc.CACertPEM)
	}
	for i := range pc.Exits {
		view.Exits = append(view.Exits, pc.Exits[i].Proxy().storageView())
	}
	return view
}

// Redacted returns a redacted copy of the proxy configuration, exits included.
func (pc *ProxyConfig) Redacted() *ProxyConfig {
	if pc == nil {
		return nil
	}
	redactedConfig := ProxyConfig{Type: pc.Type, Strategy: pc.Strategy}
	if pc.CACertPEM != nil && pc.CACertPEM.IsSet() {
		redactedConfig.CACertPEM = pc.CACertPEM.FullyRedacted()
	}
	if pc.URL != nil && pc.URL.IsSet() {
		redactedConfig.URL = pc.URL.Redacted()
	}
	if pc.Username != nil && pc.Username.IsSet() {
		redactedConfig.Username = pc.Username.Redacted()
	}
	if pc.Password != nil && pc.Password.IsSet() {
		redactedConfig.Password = pc.Password.FullyRedacted()
	}
	for i := range pc.Exits {
		redactedConfig.Exits = append(redactedConfig.Exits, pc.Exits[i].Redacted())
	}
	return &redactedConfig
}

// AllowedRequests controls which operations are permitted.
// A nil *AllowedRequests means "all operations allowed."
// A non-nil value only allows fields set to true; omitted or false fields are disallowed.
type AllowedRequests struct {
	ListModels            bool `json:"list_models"`
	ModelRetrieve         bool `json:"model_retrieve"`
	TextCompletion        bool `json:"text_completion"`
	TextCompletionStream  bool `json:"text_completion_stream"`
	ChatCompletion        bool `json:"chat_completion"`
	ChatCompletionStream  bool `json:"chat_completion_stream"`
	Responses             bool `json:"responses"`
	ResponsesStream       bool `json:"responses_stream"`
	ResponsesRetrieve     bool `json:"responses_retrieve"`
	ResponsesDelete       bool `json:"responses_delete"`
	ResponsesCancel       bool `json:"responses_cancel"`
	ResponsesInputItems   bool `json:"responses_input_items"`
	CountTokens           bool `json:"count_tokens"`
	Compaction            bool `json:"compaction"`
	Embedding             bool `json:"embedding"`
	Rerank                bool `json:"rerank"`
	Decision              bool `json:"decisions"`
	OCR                   bool `json:"ocr"`
	Speech                bool `json:"speech"`
	SpeechStream          bool `json:"speech_stream"`
	Transcription         bool `json:"transcription"`
	TranscriptionStream   bool `json:"transcription_stream"`
	ImageGeneration       bool `json:"image_generation"`
	ImageGenerationStream bool `json:"image_generation_stream"`
	ImageEdit             bool `json:"image_edit"`
	ImageEditStream       bool `json:"image_edit_stream"`
	ImageVariation        bool `json:"image_variation"`
	VideoGeneration       bool `json:"video_generation"`
	VideoEdit             bool `json:"video_edit"`
	VideoRetrieve         bool `json:"video_retrieve"`
	VideoDownload         bool `json:"video_download"`
	VideoDelete           bool `json:"video_delete"`
	VideoList             bool `json:"video_list"`
	VideoRemix            bool `json:"video_remix"`
	BatchCreate           bool `json:"batch_create"`
	BatchList             bool `json:"batch_list"`
	BatchRetrieve         bool `json:"batch_retrieve"`
	BatchCancel           bool `json:"batch_cancel"`
	BatchDelete           bool `json:"batch_delete"`
	BatchResults          bool `json:"batch_results"`
	FileUpload            bool `json:"file_upload"`
	FileList              bool `json:"file_list"`
	FileRetrieve          bool `json:"file_retrieve"`
	FileDelete            bool `json:"file_delete"`
	FileContent           bool `json:"file_content"`
	ContainerCreate       bool `json:"container_create"`
	ContainerList         bool `json:"container_list"`
	ContainerRetrieve     bool `json:"container_retrieve"`
	ContainerDelete       bool `json:"container_delete"`
	ContainerFileCreate   bool `json:"container_file_create"`
	ContainerFileList     bool `json:"container_file_list"`
	ContainerFileRetrieve bool `json:"container_file_retrieve"`
	ContainerFileContent  bool `json:"container_file_content"`
	ContainerFileDelete   bool `json:"container_file_delete"`
	Passthrough           bool `json:"passthrough"`
	PassthroughStream     bool `json:"passthrough_stream"`
	WebSocketResponses    bool `json:"websocket_responses"`
	Realtime              bool `json:"realtime"`
	Live                  bool `json:"live"`
	CachedContentCreate   bool `json:"cached_content_create"`
	CachedContentList     bool `json:"cached_content_list"`
	CachedContentRetrieve bool `json:"cached_content_retrieve"`
	CachedContentUpdate   bool `json:"cached_content_update"`
	CachedContentDelete   bool `json:"cached_content_delete"`
}

// IsOperationAllowed checks if a specific operation is allowed
func (ar *AllowedRequests) IsOperationAllowed(operation RequestType) bool {
	if ar == nil {
		return true // Default to allowed if no restrictions
	}

	switch operation {
	case ListModelsRequest:
		return ar.ListModels
	case ModelRetrieveRequest:
		return ar.ModelRetrieve
	case TextCompletionRequest:
		return ar.TextCompletion
	case TextCompletionStreamRequest:
		return ar.TextCompletionStream
	case ChatCompletionRequest:
		return ar.ChatCompletion
	case ChatCompletionStreamRequest:
		return ar.ChatCompletionStream
	case ResponsesRequest:
		return ar.Responses
	case ResponsesStreamRequest:
		return ar.ResponsesStream
	case ResponsesRetrieveRequest, ResponsesRetrieveStreamRequest:
		return ar.ResponsesRetrieve
	case ResponsesDeleteRequest:
		return ar.ResponsesDelete
	case ResponsesCancelRequest:
		return ar.ResponsesCancel
	case ResponsesInputItemsRequest:
		return ar.ResponsesInputItems
	case CountTokensRequest:
		return ar.CountTokens
	case CompactionRequest:
		return ar.Compaction
	case EmbeddingRequest:
		return ar.Embedding
	case RerankRequest:
		return ar.Rerank
	case DecisionRequest:
		return ar.Decision
	case OCRRequest:
		return ar.OCR
	case SpeechRequest:
		return ar.Speech
	case SpeechStreamRequest:
		return ar.SpeechStream
	case TranscriptionRequest:
		return ar.Transcription
	case TranscriptionStreamRequest:
		return ar.TranscriptionStream
	case ImageGenerationRequest:
		return ar.ImageGeneration
	case ImageGenerationStreamRequest:
		return ar.ImageGenerationStream
	case ImageEditRequest:
		return ar.ImageEdit
	case ImageEditStreamRequest:
		return ar.ImageEditStream
	case ImageVariationRequest:
		return ar.ImageVariation
	case VideoGenerationRequest:
		return ar.VideoGeneration
	case VideoEditRequest:
		return ar.VideoEdit
	case VideoRetrieveRequest:
		return ar.VideoRetrieve
	case VideoDownloadRequest:
		return ar.VideoDownload
	case VideoDeleteRequest:
		return ar.VideoDelete
	case VideoListRequest:
		return ar.VideoList
	case VideoRemixRequest:
		return ar.VideoRemix
	case BatchCreateRequest:
		return ar.BatchCreate
	case BatchListRequest:
		return ar.BatchList
	case BatchRetrieveRequest:
		return ar.BatchRetrieve
	case BatchCancelRequest:
		return ar.BatchCancel
	case BatchDeleteRequest:
		return ar.BatchDelete
	case BatchResultsRequest:
		return ar.BatchResults
	case FileUploadRequest:
		return ar.FileUpload
	case FileListRequest:
		return ar.FileList
	case FileRetrieveRequest:
		return ar.FileRetrieve
	case FileDeleteRequest:
		return ar.FileDelete
	case FileContentRequest:
		return ar.FileContent
	case ContainerCreateRequest:
		return ar.ContainerCreate
	case ContainerListRequest:
		return ar.ContainerList
	case ContainerRetrieveRequest:
		return ar.ContainerRetrieve
	case ContainerDeleteRequest:
		return ar.ContainerDelete
	case ContainerFileCreateRequest:
		return ar.ContainerFileCreate
	case ContainerFileListRequest:
		return ar.ContainerFileList
	case ContainerFileRetrieveRequest:
		return ar.ContainerFileRetrieve
	case ContainerFileContentRequest:
		return ar.ContainerFileContent
	case ContainerFileDeleteRequest:
		return ar.ContainerFileDelete
	case PassthroughRequest:
		return ar.Passthrough
	case PassthroughStreamRequest:
		return ar.PassthroughStream
	case WebSocketResponsesRequest:
		return ar.WebSocketResponses
	case RealtimeRequest:
		return ar.Realtime
	case LiveRequest:
		return ar.Live
	case LiveContentRequest:
		return ar.Live
	case LiveSidebandRequest:
		return ar.Live
	case CachedContentCreateRequest:
		return ar.CachedContentCreate
	case CachedContentListRequest:
		return ar.CachedContentList
	case CachedContentRetrieveRequest:
		return ar.CachedContentRetrieve
	case CachedContentUpdateRequest:
		return ar.CachedContentUpdate
	case CachedContentDeleteRequest:
		return ar.CachedContentDelete
	default:
		return false // Default to not allowed for unknown operations
	}
}

// CustomProviderConfig represent custom provider config
type CustomProviderConfig struct {
	CustomProviderKey     string                 `json:"-"`                                // Custom provider key, internally set by Bifrost
	IsKeyLess             bool                   `json:"is_key_less"`                      // Whether the custom provider requires a key (not allowed for Bedrock)
	BaseProviderType      ModelProvider          `json:"base_provider_type"`               // Base provider type
	AllowedRequests       *AllowedRequests       `json:"allowed_requests,omitempty"`       // Allowed requests for the custom provider
	RequestPathOverrides  map[RequestType]string `json:"request_path_overrides,omitempty"` // Mapping of request type to its custom path which will override the default path of the provider (not allowed for Bedrock)
	DoesNotSendDoneMarker bool                   `json:"does_not_send_done_marker"`        // Upstream ends its SSE stream after finish_reason without sending data: [DONE]
	WaitForUsage          bool                   `json:"wait_for_usage"`                   // With DoesNotSendDoneMarker, keep reading past finish_reason so the trailing usage-only chunk is not dropped (#7143). A silent upstream then ends on network_config.stream_idle_timeout_in_seconds
}

// IsOperationAllowed checks if a specific operation is allowed for this custom provider
func (cpc *CustomProviderConfig) IsOperationAllowed(operation RequestType) bool {
	if cpc == nil || cpc.AllowedRequests == nil {
		return true // Default to allowed if no restrictions
	}
	return cpc.AllowedRequests.IsOperationAllowed(operation)
}

// RawRequestResponseMode selects which requests a provider's raw request/response toggles apply to.
type RawRequestResponseMode string

const (
	RawRequestResponseModeAll        RawRequestResponseMode = "all"         // every request (default)
	RawRequestResponseModeErrorsOnly RawRequestResponseMode = "errors_only" // only attempts that reached the provider and failed
)

// IsValid reports whether m is a known mode; empty means the default ("all").
func (m RawRequestResponseMode) IsValid() bool {
	return m == "" || m == RawRequestResponseModeAll || m == RawRequestResponseModeErrorsOnly
}

// ProviderConfig represents the complete configuration for a provider.
// An array of ProviderConfig needs to be provided in GetConfigForProvider
// in your account interface implementation.
type ProviderConfig struct {
	NetworkConfig            NetworkConfig            `json:"network_config"`              // Network configuration
	ConcurrencyAndBufferSize ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size"` // Concurrency settings
	// Logger instance, can be provided by the user or bifrost default logger is used if not provided
	Logger                  Logger                  `json:"-"`
	ProxyConfig             *ProxyConfig            `json:"proxy_config,omitempty"`              // Proxy configuration
	SendBackRawRequest      bool                    `json:"send_back_raw_request"`               // Send raw request back in the bifrost response (default: false)
	SendBackRawResponse     bool                    `json:"send_back_raw_response"`              // Send raw response back in the bifrost response (default: false)
	StoreRawRequestResponse bool                    `json:"store_raw_request_response"`          // Capture raw request/response for internal logging only; strip from API responses returned to clients (default: false)
	RawRequestResponseMode  RawRequestResponseMode  `json:"raw_request_response_mode,omitempty"` // Which requests the raw toggles above apply to: "all" (default) or "errors_only"
	IgnoreProviderCost      bool                    `json:"ignore_provider_cost"`                // Ignore provider-reported usage.cost and price the request from Bifrost's catalog and overrides (default: false)
	CustomProviderConfig    *CustomProviderConfig   `json:"custom_provider_config,omitempty"`
	OpenAIConfig            *OpenAIConfig           `json:"openai_config,omitempty"`
	PromptCache             *PromptCacheConfig      `json:"prompt_cache,omitempty"`
	InjectedTools           []InjectedTool          `json:"injected_tools,omitempty"`
	Passthrough             *PassthroughPolicy      `json:"passthrough,omitempty"`          // Routes the HTTP passthrough endpoints may forward; nil forwards every route, or only inference routes to a virtual key on a built-in provider
	OnClientDisconnect      *ClientDisconnectPolicy `json:"on_client_disconnect,omitempty"` // Whether upstream calls keep running after the client disconnects; nil cancels
}

// PromptCacheConfig opts a provider into synthesizing prompt-cache breakpoints for
// requests that carry none.
//
// Agentic clients (Codex above all) send no cache markers, so providers that default
// to implicit caching slide the cached prefix onto the latest message: every turn
// rewrites the whole growing prompt at the cache-write rate and reads almost nothing
// back. On Anthropic models nothing caches at all without an explicit marker.
//
// This is off by default and deliberately so. Bifrost otherwise never invents a
// breakpoint - the four-marker ceiling is scarce and spending one the caller did not
// ask for is a cost decision that belongs to the operator, not to the gateway. See
// clampAnthropicCacheBreakpoints in core/providers/anthropic/utils.go.
type PromptCacheConfig struct {
	// AutoInject marks the first cacheable content block when the caller supplied no
	// markers of its own. The first block is the prefix an agent loop replays verbatim
	// every turn, which is what makes turn 2 onward a cache read rather than a write.
	AutoInject bool `json:"auto_inject"`
	// TTL is the lifetime requested for injected markers ("1h"). Empty means the
	// provider default (5m on Anthropic). Providers that cannot carry a TTL ignore it.
	TTL *string `json:"ttl,omitempty"`
	// InjectionPoints targets specific messages instead of the first cacheable block.
	// When non-empty it REPLACES the AutoInject strategy rather than adding to it.
	// Mirrors LiteLLM's cache_control_injection_points.
	InjectionPoints []CacheControlInjectionPoint `json:"cache_control_injection_points,omitempty"`
}

// CacheControlInjectionPoint names one place to mark. A point must carry at least one
// of Role or Index; a point with neither matches nothing and is skipped.
type CacheControlInjectionPoint struct {
	// Location is "message". Reserved for future targets (tools, system) so the config
	// shape does not have to change when they arrive.
	Location string `json:"location"`
	// Role matches messages by role ("system", "user", "assistant", "developer").
	// "user" also matches tool results: Responses function_call_output items and Chat
	// tool messages are the client-supplied turn that follows a tool call.
	Role *string `json:"role,omitempty"`
	// Index matches by position. Negative values count from the end, so -1 is the last
	// message. Out-of-range indices match nothing rather than erroring - a conversation
	// shorter than the configured index is normal, not a misconfiguration.
	Index *int `json:"index,omitempty"`
}

// CacheControlInjectionLocationMessage is the only Location value currently honoured.
const CacheControlInjectionLocationMessage = "message"

// InjectedTool is one MCP tool that Bifrost adds to every chat and responses request
// served by a provider and executes server side when the model calls it.
//
// Name is the tool name the model sees; Bifrost maps a call to it back to the MCP
// tool. The name also decides whether the tool is added or replaces one: it replaces
// any client tool of the same name, and the name InjectedToolNameWebSearch also
// replaces native web search (hosted web_search tools, web_search_options), so one
// search backend serves every model on the provider.
type InjectedTool struct {
	Name          string `json:"name"`            // tool name exposed to the model
	MCPClientName string `json:"mcp_client_name"` // configured MCP client that provides the tool
	ToolName      string `json:"tool_name"`       // tool name on the MCP server, without the "<client>-" prefix
}

// InjectedToolNameWebSearch is the injected tool name that replaces native web search.
const InjectedToolNameWebSearch = "web_search"

// OpenAIConfig holds OpenAI Responses API configuration, honoured by the OpenAI, Fireworks, Bedrock, Bedrock Mantle and Vertex providers.
type OpenAIConfig struct {
	DisableStore bool `json:"disable_store"` // When true, forces store=false on outgoing OpenAI-compatible Responses requests (default: false)
	// ExcludeChatGPTPassthroughFromLimits leaves requests on the ChatGPT sign-in passthrough
	// (/chatgpt_passthrough) out of budgets and rate limits: they are neither checked nor charged,
	// while their cost is still logged. Those calls run on the caller's ChatGPT plan, not on a
	// provider key the gateway pays for. Read on the openai provider only (default: false).
	ExcludeChatGPTPassthroughFromLimits bool `json:"exclude_chatgpt_passthrough_from_limits,omitempty"`
}

func (config *ProviderConfig) CheckAndSetDefaults() {
	if config.ConcurrencyAndBufferSize.Concurrency == 0 {
		config.ConcurrencyAndBufferSize.Concurrency = DefaultConcurrency
	}

	if config.ConcurrencyAndBufferSize.BufferSize == 0 {
		config.ConcurrencyAndBufferSize.BufferSize = DefaultBufferSize
	}

	if config.NetworkConfig.DefaultRequestTimeoutInSeconds <= 0 {
		config.NetworkConfig.DefaultRequestTimeoutInSeconds = DefaultRequestTimeoutInSeconds
	}

	if config.NetworkConfig.MaxRetries == 0 {
		config.NetworkConfig.MaxRetries = DefaultMaxRetries
	}

	if config.NetworkConfig.RetryBackoffInitial == 0 {
		config.NetworkConfig.RetryBackoffInitial = DefaultRetryBackoffInitial
	}

	if config.NetworkConfig.RetryBackoffMax == 0 {
		config.NetworkConfig.RetryBackoffMax = DefaultRetryBackoffMax
	}

	if config.NetworkConfig.StreamIdleTimeoutInSeconds <= 0 {
		config.NetworkConfig.StreamIdleTimeoutInSeconds = DefaultStreamIdleTimeoutInSeconds
	}

	if config.NetworkConfig.KeepAliveTimeoutInSeconds <= 0 {
		config.NetworkConfig.KeepAliveTimeoutInSeconds = DefaultKeepAliveTimeoutInSeconds
	}

	if config.NetworkConfig.MaxConnsPerHost <= 0 {
		config.NetworkConfig.MaxConnsPerHost = DefaultMaxConnsPerHost
	} else if config.NetworkConfig.MaxConnsPerHost > MaxConnsPerHostUpperBound {
		config.NetworkConfig.MaxConnsPerHost = MaxConnsPerHostUpperBound
	}

	// Clamp before the seconds-to-time.Duration conversion in the Bedrock
	// transport (* time.Second) can silently overflow int64.
	if config.NetworkConfig.HTTP2PingIntervalInSeconds > HTTP2PingIntervalUpperBoundSeconds {
		config.NetworkConfig.HTTP2PingIntervalInSeconds = HTTP2PingIntervalUpperBoundSeconds
	}

	// Create a defensive copy of ExtraHeaders to prevent data races
	if config.NetworkConfig.ExtraHeaders != nil {
		headersCopy := make(map[string]SecretVar, len(config.NetworkConfig.ExtraHeaders))
		maps.Copy(headersCopy, config.NetworkConfig.ExtraHeaders)
		config.NetworkConfig.ExtraHeaders = headersCopy
	}

	// Create a defensive copy of BetaHeaderOverrides to prevent data races
	if config.NetworkConfig.BetaHeaderOverrides != nil {
		overridesCopy := make(map[string]bool, len(config.NetworkConfig.BetaHeaderOverrides))
		maps.Copy(overridesCopy, config.NetworkConfig.BetaHeaderOverrides)
		config.NetworkConfig.BetaHeaderOverrides = overridesCopy
	}
}

type PostHookRunner func(ctx *BifrostContext, result *BifrostResponse, err *BifrostError) (*BifrostResponse, *BifrostError)

// FileSourceUploader is implemented by providers whose FileUpload streams
// BifrostFileUploadRequest.FileSource. For any other provider Bifrost reads FileSource into
// File before calling FileUpload, so providers that need the bytes keep working unchanged.
type FileSourceUploader interface {
	UploadsFileSource()
}

// Provider defines the interface for AI model providers.
type Provider interface {
	// GetProviderKey returns the provider's identifier
	GetProviderKey() ModelProvider
	// ListModels performs a list models request
	ListModels(ctx *BifrostContext, keys []Key, request *BifrostListModelsRequest) (*BifrostListModelsResponse, *BifrostError)
	// ModelRetrieve retrieves a single model's metadata (OpenAI-only; other providers return unsupported)
	ModelRetrieve(ctx *BifrostContext, key Key, request *BifrostModelRetrieveRequest) (*BifrostModelRetrieveResponse, *BifrostError)
	// TextCompletion performs a text completion request
	TextCompletion(ctx *BifrostContext, key Key, request *BifrostTextCompletionRequest) (*BifrostTextCompletionResponse, *BifrostError)
	// TextCompletionStream performs a text completion stream request.
	// postHookSpanFinalizer is invoked by the provider's stream goroutine on stream completion
	// (or on its panic-recovery defer) to finalize aggregated post-hook spans and release the
	// per-attempt plugin pipeline. Pass nil if the caller does not need finalization.
	TextCompletionStream(ctx *BifrostContext, postHookRunner PostHookRunner, postHookSpanFinalizer func(context.Context), key Key, request *BifrostTextCompletionRequest) (chan *BifrostStreamChunk, *BifrostError)
	// ChatCompletion performs a chat completion request
	ChatCompletion(ctx *BifrostContext, key Key, request *BifrostChatRequest) (*BifrostChatResponse, *BifrostError)
	// ChatCompletionStream performs a chat completion stream request
	ChatCompletionStream(ctx *BifrostContext, postHookRunner PostHookRunner, postHookSpanFinalizer func(context.Context), key Key, request *BifrostChatRequest) (chan *BifrostStreamChunk, *BifrostError)
	// Responses performs a completion request using the Responses API (uses chat completion request internally for non-openai providers)
	Responses(ctx *BifrostContext, key Key, request *BifrostResponsesRequest) (*BifrostResponsesResponse, *BifrostError)
	// ResponsesStream performs a completion request using the Responses API stream (uses chat completion stream request internally for non-openai providers)
	ResponsesStream(ctx *BifrostContext, postHookRunner PostHookRunner, postHookSpanFinalizer func(context.Context), key Key, request *BifrostResponsesRequest) (chan *BifrostStreamChunk, *BifrostError)
	// CountTokens performs a count tokens request
	CountTokens(ctx *BifrostContext, key Key, request *BifrostResponsesRequest) (*BifrostCountTokensResponse, *BifrostError)
	// Compaction compacts a conversation context window (OpenAI-only; other providers return unsupported)
	Compaction(ctx *BifrostContext, key Key, request *BifrostCompactionRequest) (*BifrostCompactionResponse, *BifrostError)
	// Embedding performs an embedding request
	Embedding(ctx *BifrostContext, key Key, request *BifrostEmbeddingRequest) (*BifrostEmbeddingResponse, *BifrostError)
	// Rerank performs a rerank request to reorder documents by relevance to a query
	Rerank(ctx *BifrostContext, key Key, request *BifrostRerankRequest) (*BifrostRerankResponse, *BifrostError)
	// Decision performs an decision request against an annotated function-tool definition (Typesafe-only; other providers return unsupported)
	Decision(ctx *BifrostContext, key Key, request *BifrostDecisionRequest) (*BifrostDecisionResponse, *BifrostError)
	// OCR performs an optical character recognition request on a document
	OCR(ctx *BifrostContext, key Key, request *BifrostOCRRequest) (*BifrostOCRResponse, *BifrostError)
	// Speech performs a text to speech request
	Speech(ctx *BifrostContext, key Key, request *BifrostSpeechRequest) (*BifrostSpeechResponse, *BifrostError)
	// SpeechStream performs a text to speech stream request
	SpeechStream(ctx *BifrostContext, postHookRunner PostHookRunner, postHookSpanFinalizer func(context.Context), key Key, request *BifrostSpeechRequest) (chan *BifrostStreamChunk, *BifrostError)
	// Transcription performs a transcription request
	Transcription(ctx *BifrostContext, key Key, request *BifrostTranscriptionRequest) (*BifrostTranscriptionResponse, *BifrostError)
	// TranscriptionStream performs a transcription stream request
	TranscriptionStream(ctx *BifrostContext, postHookRunner PostHookRunner, postHookSpanFinalizer func(context.Context), key Key, request *BifrostTranscriptionRequest) (chan *BifrostStreamChunk, *BifrostError)
	// ImageGeneration performs an image generation request
	ImageGeneration(ctx *BifrostContext, key Key, request *BifrostImageGenerationRequest) (
		*BifrostImageGenerationResponse, *BifrostError)
	// ImageGenerationStream performs an image generation stream request
	ImageGenerationStream(ctx *BifrostContext, postHookRunner PostHookRunner, postHookSpanFinalizer func(context.Context), key Key,
		request *BifrostImageGenerationRequest) (chan *BifrostStreamChunk, *BifrostError)
	// ImageEdit performs an image edit request
	ImageEdit(ctx *BifrostContext, key Key, request *BifrostImageEditRequest) (*BifrostImageGenerationResponse, *BifrostError)
	// ImageEditStream performs an image edit stream request
	ImageEditStream(ctx *BifrostContext, postHookRunner PostHookRunner, postHookSpanFinalizer func(context.Context), key Key,
		request *BifrostImageEditRequest) (chan *BifrostStreamChunk, *BifrostError)
	// ImageVariation performs an image variation request
	ImageVariation(ctx *BifrostContext, key Key, request *BifrostImageVariationRequest) (*BifrostImageGenerationResponse, *BifrostError)
	// VideoGeneration performs a video generation request
	VideoGeneration(ctx *BifrostContext, key Key, request *BifrostVideoGenerationRequest) (*BifrostVideoGenerationResponse, *BifrostError)
	// VideoEdit edits an existing video, returning a job in the same shape as video generation
	VideoEdit(ctx *BifrostContext, key Key, request *BifrostVideoEditRequest) (*BifrostVideoEditResponse, *BifrostError)
	// VideoRetrieve retrieves a video from the provider
	VideoRetrieve(ctx *BifrostContext, key Key, request *BifrostVideoRetrieveRequest) (*BifrostVideoGenerationResponse, *BifrostError)
	// VideoDownload downloads a video from the provider
	VideoDownload(ctx *BifrostContext, key Key, request *BifrostVideoDownloadRequest) (*BifrostVideoDownloadResponse, *BifrostError)
	// VideoDelete deletes a video from the provider
	VideoDelete(ctx *BifrostContext, key Key, request *BifrostVideoDeleteRequest) (*BifrostVideoDeleteResponse, *BifrostError)
	// VideoList lists videos from the provider
	VideoList(ctx *BifrostContext, key Key, request *BifrostVideoListRequest) (*BifrostVideoListResponse, *BifrostError)
	// VideoRemix remixes a video from the provider
	VideoRemix(ctx *BifrostContext, key Key, request *BifrostVideoRemixRequest) (*BifrostVideoGenerationResponse, *BifrostError)
	// BatchCreate creates a new batch job for asynchronous processing
	BatchCreate(ctx *BifrostContext, key Key, request *BifrostBatchCreateRequest) (*BifrostBatchCreateResponse, *BifrostError)
	// BatchList lists batch jobs
	BatchList(ctx *BifrostContext, keys []Key, request *BifrostBatchListRequest) (*BifrostBatchListResponse, *BifrostError)
	// BatchRetrieve retrieves a specific batch job
	BatchRetrieve(ctx *BifrostContext, keys []Key, request *BifrostBatchRetrieveRequest) (*BifrostBatchRetrieveResponse, *BifrostError)
	// BatchCancel cancels a batch job
	BatchCancel(ctx *BifrostContext, keys []Key, request *BifrostBatchCancelRequest) (*BifrostBatchCancelResponse, *BifrostError)
	// BatchDelete deletes a batch job
	BatchDelete(ctx *BifrostContext, keys []Key, request *BifrostBatchDeleteRequest) (*BifrostBatchDeleteResponse, *BifrostError)
	// BatchResults retrieves results from a completed batch job
	BatchResults(ctx *BifrostContext, keys []Key, request *BifrostBatchResultsRequest) (*BifrostBatchResultsResponse, *BifrostError)
	// FileUpload uploads a file to the provider
	FileUpload(ctx *BifrostContext, key Key, request *BifrostFileUploadRequest) (*BifrostFileUploadResponse, *BifrostError)
	// FileList lists files from the provider
	FileList(ctx *BifrostContext, keys []Key, request *BifrostFileListRequest) (*BifrostFileListResponse, *BifrostError)
	// FileRetrieve retrieves file metadata from the provider
	FileRetrieve(ctx *BifrostContext, keys []Key, request *BifrostFileRetrieveRequest) (*BifrostFileRetrieveResponse, *BifrostError)
	// FileDelete deletes a file from the provider
	FileDelete(ctx *BifrostContext, keys []Key, request *BifrostFileDeleteRequest) (*BifrostFileDeleteResponse, *BifrostError)
	// FileContent downloads file content from the provider
	FileContent(ctx *BifrostContext, keys []Key, request *BifrostFileContentRequest) (*BifrostFileContentResponse, *BifrostError)
	// CachedContentCreate creates a new cached content (Gemini / Vertex AI named cache lifecycle)
	CachedContentCreate(ctx *BifrostContext, key Key, request *BifrostCachedContentCreateRequest) (*BifrostCachedContentCreateResponse, *BifrostError)
	// CachedContentList lists cached contents
	CachedContentList(ctx *BifrostContext, keys []Key, request *BifrostCachedContentListRequest) (*BifrostCachedContentListResponse, *BifrostError)
	// CachedContentRetrieve retrieves a single cached content by name
	CachedContentRetrieve(ctx *BifrostContext, keys []Key, request *BifrostCachedContentRetrieveRequest) (*BifrostCachedContentRetrieveResponse, *BifrostError)
	// CachedContentUpdate updates a cached content's expiration (TTL or expireTime)
	CachedContentUpdate(ctx *BifrostContext, keys []Key, request *BifrostCachedContentUpdateRequest) (*BifrostCachedContentUpdateResponse, *BifrostError)
	// CachedContentDelete deletes a cached content by name
	CachedContentDelete(ctx *BifrostContext, keys []Key, request *BifrostCachedContentDeleteRequest) (*BifrostCachedContentDeleteResponse, *BifrostError)
	// ContainerCreate creates a new container
	ContainerCreate(ctx *BifrostContext, key Key, request *BifrostContainerCreateRequest) (*BifrostContainerCreateResponse, *BifrostError)
	// ContainerList lists containers
	ContainerList(ctx *BifrostContext, keys []Key, request *BifrostContainerListRequest) (*BifrostContainerListResponse, *BifrostError)
	// ContainerRetrieve retrieves a specific container
	ContainerRetrieve(ctx *BifrostContext, keys []Key, request *BifrostContainerRetrieveRequest) (*BifrostContainerRetrieveResponse, *BifrostError)
	// ContainerDelete deletes a container
	ContainerDelete(ctx *BifrostContext, keys []Key, request *BifrostContainerDeleteRequest) (*BifrostContainerDeleteResponse, *BifrostError)
	// ContainerFileCreate creates a file in a container
	ContainerFileCreate(ctx *BifrostContext, key Key, request *BifrostContainerFileCreateRequest) (*BifrostContainerFileCreateResponse, *BifrostError)
	// ContainerFileList lists files in a container
	ContainerFileList(ctx *BifrostContext, keys []Key, request *BifrostContainerFileListRequest) (*BifrostContainerFileListResponse, *BifrostError)
	// ContainerFileRetrieve retrieves a file from a container
	ContainerFileRetrieve(ctx *BifrostContext, keys []Key, request *BifrostContainerFileRetrieveRequest) (*BifrostContainerFileRetrieveResponse, *BifrostError)
	// ContainerFileContent retrieves the content of a file from a container
	ContainerFileContent(ctx *BifrostContext, keys []Key, request *BifrostContainerFileContentRequest) (*BifrostContainerFileContentResponse, *BifrostError)
	// ContainerFileDelete deletes a file from a container
	ContainerFileDelete(ctx *BifrostContext, keys []Key, request *BifrostContainerFileDeleteRequest) (*BifrostContainerFileDeleteResponse, *BifrostError)
	// Passthrough executes a non-streaming passthrough; body is fully buffered.
	Passthrough(ctx *BifrostContext, key Key, req *BifrostPassthroughRequest) (*BifrostPassthroughResponse, *BifrostError)
	// PassthroughStream executes a streaming passthrough, forwarding raw response bytes as BifrostStreamChunks.
	PassthroughStream(ctx *BifrostContext, postHookRunner PostHookRunner, postHookSpanFinalizer func(context.Context), key Key, req *BifrostPassthroughRequest) (chan *BifrostStreamChunk, *BifrostError)
}

// ResponsesLifecycleProvider is an optional interface for OpenAI-style Responses API
// secondary verbs (retrieve, delete, cancel, list input items). Checked via type assertion
// in core dispatch; providers that do not implement it return unsupported_operation.
type ResponsesLifecycleProvider interface {
	ResponsesRetrieve(ctx *BifrostContext, key Key, req *BifrostResponsesRetrieveRequest) (*BifrostResponsesResponse, *BifrostError)
	// ResponsesRetrieveStream replays a stored response as an SSE stream (OpenAI GET /v1/responses/{id}?stream=true).
	ResponsesRetrieveStream(ctx *BifrostContext, postHookRunner PostHookRunner, postHookSpanFinalizer func(context.Context), key Key, req *BifrostResponsesRetrieveRequest) (chan *BifrostStreamChunk, *BifrostError)
	ResponsesDelete(ctx *BifrostContext, key Key, req *BifrostResponsesDeleteRequest) (*BifrostResponsesDeleteResponse, *BifrostError)
	ResponsesCancel(ctx *BifrostContext, key Key, req *BifrostResponsesCancelRequest) (*BifrostResponsesResponse, *BifrostError)
	ResponsesInputItems(ctx *BifrostContext, key Key, req *BifrostResponsesInputItemsRequest) (*BifrostResponsesInputItemsResponse, *BifrostError)
}

// CustomToolProvider lets a provider veto native custom tools on the endpoint
// selected for this attempt.
type CustomToolProvider interface {
	SupportsCustomTools(ctx *BifrostContext, key Key, model string, requestType RequestType) bool
}

// ResponsesNamespaceToolProvider is an optional interface for providers whose
// support for OpenAI Responses `namespace` tools depends on how the attempt is
// routed, not on the provider key alone. Bedrock is the case: a gpt model goes to
// the Mantle OpenAI-compatible endpoint, which accepts namespaces, while Claude goes
// to Converse or the Anthropic Messages surface, which do not. Checked via type
// assertion in core dispatch before namespace tools are flattened; providers that do
// not implement it fall back to a per-provider default in core/providers/utils.
type ResponsesNamespaceToolProvider interface {
	SupportsResponsesNamespaceTools(ctx *BifrostContext, key Key, model string) bool
}

// WebSocketCapableProvider is an optional interface that providers can implement
// to indicate support for the OpenAI Responses API WebSocket Mode.
// Checked via type assertion: provider.(WebSocketCapableProvider).
// Providers that implement this interface will have native WS upstream connections
// instead of the HTTP bridge fallback for Responses WS mode.
type WebSocketCapableProvider interface {
	// SupportsWebSocketMode returns true if the provider supports the Responses API WebSocket Mode.
	SupportsWebSocketMode() bool
	// WebSocketResponsesURL returns the WebSocket URL for the Responses API.
	WebSocketResponsesURL(key Key) string
	// WebSocketHeaders returns the headers required for the upstream WebSocket connection.
	WebSocketHeaders(key Key) map[string]string
}
