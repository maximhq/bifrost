//go:build !tinygo && !wasm

// Package schemas defines the core schemas and types used by the Bifrost system.
package schemas

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// OAuth-related errors
var (
	ErrOAuth2ConfigNotFound       = errors.New("oauth2 config not found")
	ErrOAuth2ProviderNotAvailable = errors.New("oauth2 provider not available")
	ErrOAuth2TokenExpired         = errors.New("oauth2 token expired")
	ErrOAuth2TokenInvalid         = errors.New("oauth2 token invalid")
	ErrOAuth2RefreshFailed        = errors.New("oauth2 token refresh failed")
	ErrOAuth2NotPerUserSession    = errors.New("state does not match a per-user oauth session")
	ErrOAuth2TokenNotFound        = errors.New("per-user oauth token not found for this identity and mcp server")
	ErrOAuth2FlowNotPending       = errors.New("oauth flow is not in pending state")
	ErrOAuth2FlowExpired          = errors.New("oauth flow has expired")
	// ErrTokenExchangeUnavailable means delegated token exchange cannot run:
	// no identity-provider integration with an exchange client is configured
	// (nil TokenExchangeIdPResolver, or Available() == false).
	ErrTokenExchangeUnavailable = errors.New("delegated token exchange is not available: identity-provider integration with an exchange client is not configured")
	// ErrExchangeSubjectTokenMissing means the request carried no caller
	// identity-provider token to use as the exchange subject.
	ErrExchangeSubjectTokenMissing = errors.New("no caller identity-provider token available to exchange")
	// ErrStoredSignInExpired means a request that qualified for the
	// stored-session fallback found no usable stored sign-in: the user has
	// none left, or it can no longer be renewed. Only signing in to Bifrost
	// again produces a new one.
	ErrStoredSignInExpired = errors.New("stored identity-provider sign-in has expired")
	// ErrMCPReconnectNotApplicable signals that the reconnect operation is not
	// meaningful for this client type — e.g. per-user OAuth clients, where
	// each user manages their own auth and there is no shared upstream
	// connection to "reconnect". Distinct from "not implemented".
	ErrMCPReconnectNotApplicable = errors.New("reconnect is not applicable for this client type")
	// ErrMCPClientNotFound signals that no MCP client is registered under the
	// given ID. Callers that surface this to an operator should map it to a
	// 404 rather than a generic failure.
	ErrMCPClientNotFound = errors.New("mcp client not found")
	// ErrMCPRefreshNotApplicable signals that an on-demand tool refresh is not
	// meaningful for this client right now — it is disabled, its credential is
	// confirmed dead, or it is still awaiting the one-time admin verification
	// flow. The request is well-formed; the client is just not in a state
	// where discovery means anything. Distinct from a discovery failure.
	ErrMCPRefreshNotApplicable = errors.New("tool refresh is not applicable for this client's current state")
)

// MCPInboundBearerOmittedReason says why a request that presented an identity-provider token reached
// token-exchange resolution without one to exchange. Only the auth layer that handled the inbound
// credential knows the difference between a token it rejected and no token at all, and it records
// the rejection under BifrostContextKeyMCPInboundBearerOmitted so the refusal a caller reads back
// names the actual cause. A request with no record simply carried no token.
type MCPInboundBearerOmittedReason string

const (
	// MCPInboundBearerRejected: the identity-provider token failed validation, so nothing verified
	// could be exchanged on the caller's behalf.
	MCPInboundBearerRejected MCPInboundBearerOmittedReason = "rejected"
)

// MCPAuthRequiredKind discriminates the kind of inline-401 auth flow surfaced
// to the caller. The value lands in MCPAuthRequiredError.Kind and on the wire
// under extra_fields.mcp_auth_required.kind.
const (
	MCPAuthRequiredKindOAuth    = "oauth"
	MCPAuthRequiredKindHeaders  = "headers"
	MCPAuthRequiredKindExchange = "exchange"
)

// MCPToolCallKind says why core vouches for an MCP tool call it runs, when it
// does. A plugin that gates MCP tools reads it (bifrost.MCPToolCallKindOf) to
// authorize such a call differently from a tool the caller picked out of their
// own grants. Only core can record it, so no plugin or caller can claim it.
type MCPToolCallKind uint8

const (
	MCPToolCallKindNone     MCPToolCallKind = iota // a call core does not vouch for
	MCPToolCallKindInjected                        // a provider-injected tool the operator configured: no tool permit names it, and none applies
	MCPToolCallKindConnect                         // the connect tool of a client with per_user_discovery on: allowed by access to the client
)

// MCPAuthRequiredError is returned when a per-user MCP credential is missing
// and the caller must complete an inline auth flow (OAuth dance or headers
// submission) before tool execution can proceed.
//
// Kind discriminates which set of fields is populated:
//   - "oauth":    AuthorizeURL, SessionID
//   - "headers":  SubmitURL, SessionID, RequiredHeaderKeys, AdminHeaderKeys
//   - "exchange": SubjectTokenMissing, ExchangeError (no interactive flow:
//     the caller fixes the request credential and retries; there is no URL
//     to visit and no flow row to track)
//
// SessionID is shared by both Kinds: for "oauth" it is the
// mcp_per_user_oauth_flows row ID, for "headers" the
// mcp_per_user_header_flows row ID. Either way it lets the caller
// reference the pending flow row without parsing the URL fragment.
//
// Common fields (MCPClientID, MCPClientName, Message) are always set.
type MCPAuthRequiredError struct {
	Kind          string `json:"kind"`
	MCPClientID   string `json:"mcp_client_id"`
	MCPClientName string `json:"mcp_client_name"`
	Message       string `json:"message"`

	// OAuth-specific fields (populated when Kind == "oauth"). SessionID is
	// also populated for Kind == "headers" — see the type-level comment.
	AuthorizeURL string `json:"authorize_url,omitempty"`
	SessionID    string `json:"session_id,omitempty"`

	// Headers-specific fields (populated when Kind == "headers"). SubmitURL is
	// the workspace landing page where the user provides values for
	// RequiredHeaderKeys; AdminHeaderKeys lists the admin-set static headers
	// (names only, no values) for context display.
	SubmitURL          string   `json:"submit_url,omitempty"`
	RequiredHeaderKeys []string `json:"required_header_keys,omitempty"`
	AdminHeaderKeys    []string `json:"admin_header_keys,omitempty"`

	// Exchange-specific fields (populated when Kind == "exchange").
	// SubjectTokenMissing is true when the request carried no caller token to
	// exchange; false means a token was present but the identity provider
	// rejected the exchange, with ExchangeError carrying the provider's
	// error/error_description for display. A request that fell back to the
	// user's stored sign-in reports the same way: true when that sign-in has
	// expired, false when the provider rejected the stored token.
	SubjectTokenMissing bool   `json:"subject_token_missing,omitempty"`
	ExchangeError       string `json:"exchange_error,omitempty"`
}

func (e *MCPAuthRequiredError) Error() string {
	return e.Message
}

// MCPAuthTempTokenReminder is appended to MCPAuthRequiredError.Message when the
// auth URL carries a `#t=<token>` temp-token fragment (see
// MCPAuthURLHasTempTokenFragment). The fragment is deliberately never sent to
// the server (unlike a query param, it's not logged or forwarded as a
// Referer), but that also makes it easy for an LLM relaying the link to a
// human to mistake it for a non-essential anchor and drop it, breaking the
// link. Spelling this out in the message itself is the cheapest way to stop
// that from happening.
const MCPAuthTempTokenReminder = " IMPORTANT: this link includes a required fragment after the '#' character (a one-time auth token). Copy and share the ENTIRE URL exactly as given, including everything after the '#' — the link will not work without it."

// MCPAuthURLHasTempTokenFragment reports whether authURL carries the `#t=`
// temp-token fragment minted by InitiateUserOAuthFlow /
// InitiateUserSubmissionFlow. Callers use this to decide whether
// MCPAuthTempTokenReminder applies — the mint is best-effort (see those
// functions' docs), so the fragment isn't always present even when
// MCPEnableTempTokenAuth is on.
func MCPAuthURLHasTempTokenFragment(authURL string) bool {
	return strings.Contains(authURL, "#t=")
}

// MCPUserOAuthRequiredError is an alias retained for backward compatibility
// with callers that referenced the OAuth-only error type before headers auth
// was added. New code should use MCPAuthRequiredError directly.
//
// Deprecated: use MCPAuthRequiredError.
type MCPUserOAuthRequiredError = MCPAuthRequiredError

// MCPCredentialStore is the single source of truth for MCP credential resolution.
// It exposes three predicates that MCPManager consumes uniformly:
//
//   - ConnectionHeaders         — headers attached to opening an upstream transport
//   - RequestHeaders            — per-message headers on an already-open transport
//   - RequiresPerCallConnection — whether each call needs an ephemeral transport
//
// Storage lifecycle (orphaning on VK reassignment, cascade on client delete)
// is NOT part of this interface — those concerns stay in the configstore
// layer where transactional atomicity is preserved.
type MCPCredentialStore interface {
	// ConnectionHeaders returns the headers to attach when opening an upstream
	// transport. Called from two sites:
	//
	//  1. At AddClient / Reconnect / UpdateClientCredentials for shared-
	//     connection auth types (none, headers, server_oauth). The caller
	//     wraps the Bifrost lifecycle context into a synthetic BifrostContext
	//     with no identity, so the resolver returns admin-level headers
	//     (static config + admin Bearer for server_oauth).
	//
	//  2. Per call inside the ephemeral-transport path for per-user auth
	//     types. The caller passes the real request BifrostContext, and the
	//     resolver returns the caller's full set (static + filtered
	//     context-extras + per-user auth).
	//
	// May return *MCPAuthRequiredError when a per-user credential is missing
	// and the caller must complete an inline auth flow (OAuth dance or
	// headers submission) before retrying.
	ConnectionHeaders(ctx *BifrostContext, config *MCPClientConfig) (http.Header, error)

	// RequestHeaders returns the per-message headers attached to each
	// CallTool / ListTools / Ping that flows over an already-open
	// transport — currently just the filtered context-extras
	// (BifrostContextKeyMCPExtraHeaders, scoped by config.AllowedExtraHeaders).
	//
	// Only meaningful when the connection is shared
	// (RequiresPerCallConnection is false). Per-user types embed all
	// caller-specific headers in the ephemeral transport itself via
	// ConnectionHeaders; the caller skips RequestHeaders in that path.
	RequestHeaders(ctx *BifrostContext, config *MCPClientConfig) (http.Header, error)

	// RequiresPerCallConnection reports whether each tool invocation needs a
	// freshly-built ephemeral upstream connection (rather than reusing a
	// shared persistent one). True for per-user auth types; false for
	// shared (none, headers, oauth-server-level).
	RequiresPerCallConnection(config *MCPClientConfig) bool

	// ForceRefresh unconditionally refreshes the credential backing config,
	// bypassing whatever lazy expiry gate ConnectionHeaders' normal
	// resolution path applies. Called when a live upstream tool call was
	// rejected despite Bifrost's own bookkeeping saying the credential was
	// still good — the premise being that the local bookkeeping is what's
	// stale, not necessarily the credential. A no-op returning nil for auth
	// types with nothing to refresh (none, static headers, per-user headers).
	ForceRefresh(ctx *BifrostContext, config *MCPClientConfig) error

	// AdminConnectionHeaders resolves the retained admin bootstrap-verification
	// credential's connection headers, for periodic tool-discovery refresh
	// (the tool syncer's per-user path — see ClientToolSyncer.performSync)
	// rather than a real caller's per-call credential (that's ConnectionHeaders'
	// job, which raises an interactive *MCPAuthRequiredError on a miss since
	// there's a real caller to redirect). The syncer has no caller to redirect,
	// so a miss here is just a plain error the syncer logs and retries next
	// cycle. Meaningful only for per_user_oauth/per_user_headers resolvers,
	// which keep this credential alive specifically for this purpose. Every
	// other resolver type errors: there's no separate "admin" credential
	// distinct from the shared one for those auth types.
	AdminConnectionHeaders(ctx context.Context, config *MCPClientConfig) (http.Header, error)
}

// MCPConfig represents the configuration for MCP integration in Bifrost.
// It enables tool auto-discovery and execution from local and external MCP servers.
// The MCP clients themselves come from the Account (GetConfiguredMCPClients and
// GetConfigForMCPClient), not from this struct.
type MCPConfig struct {
	ToolManagerConfig *MCPToolManagerConfig `json:"tool_manager_config,omitempty"` // MCP tool manager configuration
	ToolSyncInterval  time.Duration         `json:"tool_sync_interval,omitempty"`  // Global default interval for syncing tools from MCP servers (0 = use default 10 min)
	// MaxProtocolVersion caps the MCP protocol version offered to upstreams ("" or "auto" = newest supported).
	MaxProtocolVersion string `json:"max_protocol_version,omitempty"`
	// ServerMaxProtocolVersion caps the MCP protocol version Bifrost's own /mcp serves to clients ("" or "auto" = newest supported).
	ServerMaxProtocolVersion string `json:"server_max_protocol_version,omitempty"`

	// VirtualMCPs are Virtual MCP definitions declared in config.json: named bundles of tools from one
	// or more MCP clients, served at /mcp/<endpoint_slug> and assignable to virtual keys. Reconciled
	// into the config store at load. This is the canonical key; mcp.tool_groups is a deprecated alias.
	VirtualMCPs []VirtualMCPConfig `json:"virtual_mcps,omitempty"`

	// Function to fetch a new request ID for each tool call result message in agent mode,
	// this is used to ensure that the tool call result messages are unique and can be tracked in plugins or by the user.
	// This id is attached to ctx.Value(schemas.BifrostContextKeyRequestID) in the agent mode.
	// If not provider, same request ID is used for all tool call result messages without any overrides.
	FetchNewRequestIDFunc func(ctx *BifrostContext) string `json:"-"`

	// PluginPipelineProvider returns a plugin pipeline for running MCP plugin hooks.
	// Used when executeCode tool calls nested MCP tools to ensure plugins run for them.
	// The plugin pipeline should be released back to the pool using ReleasePluginPipeline.
	PluginPipelineProvider func() interface{} `json:"-"`

	// ReleasePluginPipeline releases a plugin pipeline back to the pool.
	// This should be called after the plugin pipeline is no longer needed.
	ReleasePluginPipeline func(pipeline interface{}) `json:"-"`

	// InProcessServerFactory builds the in-process MCP server for connection types
	// that synthesize one instead of dialing a remote (MCPConnectionTypeOpenAPI).
	// Core invokes it on every connect of such a client and never persists the
	// result, so reconnects and spec changes always rebuild from the current config.
	// The transport registers framework/openapimcp.Factory here; Go SDK users opt in
	// the same way. Nil means openapi clients fail to connect with a clear error.
	InProcessServerFactory InProcessServerFactory `json:"-"`

	// SharedDiscoveryStore is where the manager keeps the discoveries of
	// clients without per_user_discovery, one per client served to every
	// caller. It is used only together with PerUserDiscoveryStore: when either
	// is nil, these discoveries are kept in memory.
	// BifrostConfig.MCPSharedDiscoveryStore fills it when it is unset,
	// including for a manager created on first use.
	SharedDiscoveryStore MCPDiscoveryStore `json:"-"`

	// PerUserDiscoveryStore is where the manager keeps the discoveries of
	// clients with per_user_discovery on, one per caller. Nil leaves such a
	// client with no tools for anyone, and keeps shared discoveries in memory
	// even when SharedDiscoveryStore is set. BifrostConfig.MCPPerUserDiscoveryStore
	// fills it when it is unset, including for a manager created on first use.
	PerUserDiscoveryStore MCPDiscoveryStore `json:"-"`
}

// MCPDiscovery is what discovering one MCP client produced, as one caller sees
// it: the tools keyed by "<client>-<tool>", where <tool> is the upstream's own
// name (execution strips only the client prefix), the upstream's initialize
// `instructions`, its resources, resource templates and prompts (prompt names
// prefixed like tools; resource URIs and templates are the server's own), and
// when the upstream last answered tools/list for it.
//
// Everything here comes from one handshake under one credential, so it is
// stored, replaced and served as a unit: a store that gives a caller its own
// tools gives that caller the instructions that came with them. Anything else
// a server advertises per caller belongs here for the same reason.
//
// Values handed out by a store are shared snapshots — callers must not
// mutate the maps or slices.
type MCPDiscovery struct {
	Tools             map[string]ChatTool
	Instructions      string                 // Upstream initialize `instructions`, "" when it advertises none; replaced, never appended to
	Resources         []mcp.Resource         // As the server lists them
	ResourceTemplates []mcp.ResourceTemplate // As the server lists them
	Prompts           []mcp.Prompt           // Names prefixed with the client name, like tools
	// DiscoveredAt is when this discovery's tools were produced by an
	// upstream tools/list. The manager compares it against a client's tool
	// sync interval to decide when a refresh is due. Zero means unknown (e.g.
	// restored from a store), which reads as "not due".
	DiscoveredAt time.Time
}

// GetTools returns the discovery's tools; nil-safe, so a store's "nothing
// recorded for this client" reads as an empty tool list without branching at
// call sites.
func (d *MCPDiscovery) GetTools() map[string]ChatTool {
	if d == nil {
		return nil
	}
	return d.Tools
}

// GetInstructions returns the discovery's upstream instructions; nil-safe like
// GetTools.
func (d *MCPDiscovery) GetInstructions() string {
	if d == nil {
		return ""
	}
	return d.Instructions
}

// IsEmpty reports whether the discovery holds no tools, instructions,
// resources, resource templates or prompts; nil-safe like GetTools. An empty
// tool map counts as no tools, so a discovery that found nothing at all is
// empty.
func (d *MCPDiscovery) IsEmpty() bool {
	return d == nil || (len(d.Tools) == 0 && d.Instructions == "" && len(d.Resources) == 0 &&
		len(d.ResourceTemplates) == 0 && len(d.Prompts) == 0)
}

// MCPDiscoveryStore holds the discovery results of MCP clients. It is a plain
// mapping: discovery, refresh, and every upstream interaction stay with the
// caller (the MCP manager); the store only records results and answers
// lookups. An implementation may keep them in memory or persist them; the
// manager depends on neither.
//
// Every method takes the client and the caller's ctx. The manager keeps two:
// a shared store, holding the one discovery every caller of a shared client
// sees (MCPConfig.SharedDiscoveryStore, in memory by default), and a per-user
// store for clients with per_user_discovery on, holding one discovery per
// caller (MCPConfig.PerUserDiscoveryStore). A per-user store resolves the
// caller off ctx the way the per-user credential lookup does (user or
// virtual key), so a discovery lands under the same identity as the
// credential it was made with when it is written with that credential's ctx.
//
// The manager reads and writes the shared store while holding its own lock,
// so no shared store method may block: a persistent one writes in the
// background. It calls the per-user store under that lock only with its own
// ctx, which names no caller, and serves requests from both outside it.
//
// Implementations must be safe for concurrent use.
type MCPDiscoveryStore interface {
	// GetDiscovery returns the discovery the caller on ctx sees for client,
	// or nil when there is none.
	GetDiscovery(ctx context.Context, client *MCPClientConfig) *MCPDiscovery
	// SetDiscovery replaces the caller's discovery for client wholesale.
	// Every write carries a complete discovery result; merging would keep
	// tools the upstream has since withdrawn.
	//
	// The manager writes shared discoveries under its own lock so a result
	// and the connection state it belongs to land atomically, so the built-in
	// store never blocks on I/O for a shared client. A per-caller store may
	// read through to a database; the manager calls it outside its lock, and
	// a write on the manager's own ctx (no caller) is refused before any I/O.
	SetDiscovery(ctx context.Context, client *MCPClientConfig, discovery *MCPDiscovery) error
	// DeleteDiscovery removes the caller's discovery for client. Deleting one
	// that does not exist is not an error.
	DeleteDiscovery(ctx context.Context, client *MCPClientConfig) error
}

// ErrMCPOpenAPIConfigInvalid marks a permanent failure to synthesize an openapi
// client's server: the spec does not parse, yields no usable operations, or the
// client is misconfigured (no factory registered, no openapi_config). Factories
// wrap such errors with it (errors.Is) so the connect path fails fast instead of
// running its transient-error retry schedule; a failed spec_url fetch is left
// unwrapped and keeps retrying like any other dial.
var ErrMCPOpenAPIConfigInvalid = errors.New("openapi client configuration cannot produce a server")

// InProcessServerDeps is what core hands to an InProcessServerFactory so the
// synthesized server's tool handlers reach the upstream the same way core's own
// transports would.
type InProcessServerDeps struct {
	HTTPClient     *http.Client                                   // TLS, proxy and public-target rules of the client already applied
	SpecHTTPClient *http.Client                                   // fetches spec_url: HTTPClient without request signing; nil means HTTPClient
	Headers        func(ctx context.Context) (http.Header, error) // Static config headers + resolved credentials + allow-listed per-request extras
	Logger         Logger
}

// InProcessServerFactory synthesizes an in-process MCP server for config. ctx is
// the connect context (bounded by the connection-establish timeout).
type InProcessServerFactory func(ctx context.Context, config *MCPClientConfig, deps InProcessServerDeps) (*server.MCPServer, error)

// VirtualMCPConfig is a Virtual MCP declared in config.json (mcp.virtual_mcps). It reconciles into a
// Virtual MCP in the config store: a bundle of tools from one or more MCP clients, served at
// /mcp/<endpoint_slug> and attachable to virtual keys.
type VirtualMCPConfig struct {
	// ID, when set, updates the Virtual MCP with this DB id rather than matching by name.
	ID uint `json:"id,omitempty"`
	// Name is the display name (required, unique).
	Name string `json:"name"`
	// EndpointSlug is the URL-safe path the Virtual MCP is served at (/mcp/<slug>). Honored on create
	// only (immutable after); derived from the name when omitted. Unique across Virtual MCPs and MCP clients.
	EndpointSlug string `json:"endpoint_slug,omitempty"`
	// Description is free text.
	Description *string `json:"description,omitempty"`
	// Enabled defaults to true when omitted; a disabled Virtual MCP is not served.
	Enabled *bool `json:"enabled,omitempty"`
	// Tools are the per-client tool specs the Virtual MCP exposes (required).
	Tools []MCPToolSpecConfig `json:"tools"`
	// VirtualKeyIDs are the virtual keys this Virtual MCP is attached to (reachable through them).
	VirtualKeyIDs []string `json:"virtual_key_ids,omitempty"`
}

// MCPToolSpecConfig names a source MCP client (by id or name) and which of its tools a Virtual MCP
// exposes: ["*"] = all (including future tools), [] = none, a named list = only those.
type MCPToolSpecConfig struct {
	MCPClientID   string   `json:"mcp_client_id,omitempty"`
	MCPClientName string   `json:"mcp_client_name,omitempty"`
	ToolNames     []string `json:"tool_names,omitempty"`
}

// UnmarshalJSON supports Go duration strings (e.g. "10m") for tool_sync_interval.
// Numeric values remain supported for backward compatibility (treated as raw nanoseconds).
func (c *MCPConfig) UnmarshalJSON(data []byte) error {
	type alias MCPConfig
	aux := &struct {
		ToolSyncInterval *json.Number `json:"tool_sync_interval,omitempty"`
		*alias
	}{alias: (*alias)(c)}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(aux); err == nil {
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return errors.New("trailing JSON data")
		}
		if aux.ToolSyncInterval == nil {
			return nil
		}
		dur, parseErr := parseFlexibleDurationField(*aux.ToolSyncInterval, "tool_sync_interval")
		if parseErr != nil {
			return parseErr
		}
		c.ToolSyncInterval = dur
		return nil
	}

	// Allow Go duration strings while keeping numeric tokens as json.Number.
	auxStr := &struct {
		ToolSyncInterval *string `json:"tool_sync_interval,omitempty"`
		*alias
	}{alias: (*alias)(c)}
	if err := json.Unmarshal(data, auxStr); err != nil {
		return err
	}
	if auxStr.ToolSyncInterval == nil {
		return nil
	}
	dur, err := parseFlexibleDurationField(*auxStr.ToolSyncInterval, "tool_sync_interval")
	if err != nil {
		return err
	}
	c.ToolSyncInterval = dur
	return nil
}

type MCPToolManagerConfig struct {
	// ToolExecutionTimeout accepts a Go duration string (e.g. "30s", "2m") or a
	// bare integer treated as seconds (e.g. 30 → 30s). This intentionally differs
	// from schemas.Duration, which treats bare integers as nanoseconds.
	ToolExecutionTimeout  Duration             `json:"tool_execution_timeout"`
	MaxAgentDepth         int                  `json:"max_agent_depth"`
	CodeModeBindingLevel  CodeModeBindingLevel `json:"code_mode_binding_level,omitempty"`  // How tools are exposed in VFS: "server" or "tool"
	DisableAutoToolInject bool                 `json:"disable_auto_tool_inject,omitempty"` // When true, MCP tools are not injected into requests by default
	// MaxInstructionsPerClient bounds one server's forwarded instructions, in bytes. 0 is the default.
	MaxInstructionsPerClient int `json:"max_instructions_per_client,omitempty"`
	// MaxInstructionsTotal bounds the whole aggregate, in bytes. 0 is the default.
	MaxInstructionsTotal  int                `json:"max_instructions_total,omitempty"`
	CodeModeLimits        *MCPCodeModeLimits `json:"code_mode_limits,omitempty"`        // Per-execution code mode budgets; nil keeps the defaults
	OAuthPrivateAllowlist []string           `json:"oauth_private_allowlist,omitempty"` // Private hosts, IPs and CIDRs the MCP OAuth chain may reach for clients registered with admin auth
	// CodeModeDiscoveryRanker ranks listToolFiles queries with an external HTTP ranker or a decision model; nil uses only the built-in lexical ranking
	CodeModeDiscoveryRanker *MCPCodeModeDiscoveryRanker `json:"code_mode_discovery_ranker,omitempty"`
}

// Bounds on MCPCodeModeDiscoveryRanker.TimeoutSeconds.
const (
	DefaultCodeModeDiscoveryRankerTimeout = 5 * time.Second
	MaxCodeModeDiscoveryRankerTimeout     = 30 * time.Second
)

// MCPCodeModeDiscoveryRanker configures an optional ranker for
// listToolFiles(query=...), which Bifrost falls back from to its lexical
// ranking on any failure. Either Bifrost POSTs the query and the tools the
// caller can already see to URL, or it asks DecisionModel, through its own
// decision API, which of those tools fit the query. The two are mutually
// exclusive; with neither set the ranker is disabled.
type MCPCodeModeDiscoveryRanker struct {
	URL            string   `json:"url"`                       // http(s) endpoint that receives the ranking request
	TokenFile      string   `json:"token_file,omitempty"`      // Optional file holding a bearer token, read on every request so it can rotate
	DecisionModel  string   `json:"decision_model,omitempty"`  // "provider/model" asked through the decision API instead of an external URL
	Fallbacks      []string `json:"fallbacks,omitempty"`       // "provider/model" fallbacks for DecisionModel, tried in order
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"` // Bound on one ranking call; 0 uses the 5s default, at most 30
}

// Timeout returns the bound on one ranking call, with the default applied.
func (r MCPCodeModeDiscoveryRanker) Timeout() time.Duration {
	if r.TimeoutSeconds <= 0 {
		return DefaultCodeModeDiscoveryRankerTimeout
	}
	return time.Duration(r.TimeoutSeconds) * time.Second
}

// Enabled reports whether a URL or a decision model is set.
func (r MCPCodeModeDiscoveryRanker) Enabled() bool {
	return r.URL != "" || r.DecisionModel != ""
}

// Validate rejects a ranker that cannot be called safely. A ranker with neither
// a URL nor a decision model is valid and disables ranking.
func (r MCPCodeModeDiscoveryRanker) Validate() error {
	maxSeconds := int(MaxCodeModeDiscoveryRankerTimeout / time.Second)
	// Compared in seconds: converting first would overflow for huge values.
	if r.TimeoutSeconds < 0 || r.TimeoutSeconds > maxSeconds {
		return fmt.Errorf("code mode discovery ranker timeout_seconds must be between 0 and %d", maxSeconds)
	}
	if r.DecisionModel != "" {
		if r.URL != "" || r.TokenFile != "" {
			return fmt.Errorf("code mode discovery ranker decision_model cannot be combined with url or token_file")
		}
		if _, _, err := ParseCodeModeDiscoveryRankerModel(r.DecisionModel); err != nil {
			return fmt.Errorf("code mode discovery ranker decision_model: %w", err)
		}
		for i, fallback := range r.Fallbacks {
			if _, _, err := ParseCodeModeDiscoveryRankerModel(fallback); err != nil {
				return fmt.Errorf("code mode discovery ranker fallbacks[%d]: %w", i, err)
			}
		}
		return nil
	}
	if len(r.Fallbacks) > 0 {
		return fmt.Errorf("code mode discovery ranker fallbacks require decision_model")
	}
	if r.URL == "" {
		return nil
	}
	// The parser error quotes the URL, which may carry credentials: name the setting only.
	u, err := url.Parse(r.URL)
	if err != nil {
		return fmt.Errorf("code mode discovery ranker url is not a valid URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("code mode discovery ranker url must be an absolute http or https URL with a host")
	}
	if u.User != nil {
		return fmt.Errorf("code mode discovery ranker url must not carry credentials; use token_file")
	}
	// The token file is sent as a bearer token on every request; plain http would expose it on the network path.
	if r.TokenFile != "" && !IsHTTPSOrLoopbackURL(r.URL) {
		return fmt.Errorf("code mode discovery ranker url must use https when token_file is set; plain http is allowed only for loopback")
	}
	return nil
}

// ParseCodeModeDiscoveryRankerModel splits a "provider/model" reference. The
// provider prefix is required, since the ranker has no request whose provider
// it could default to; it is not checked against the known providers, so a
// custom provider can serve the ranker.
func ParseCodeModeDiscoveryRankerModel(value string) (ModelProvider, string, error) {
	provider, model, ok := strings.Cut(value, "/")
	if !ok || provider == "" || model == "" || strings.TrimSpace(value) != value || strings.ContainsAny(provider, " \t\r\n") {
		return "", "", fmt.Errorf("%q must be provider/model", value)
	}
	return ModelProvider(provider), model, nil
}

// MCPDiscoveryRankerCall is one decision request the code mode discovery
// ranker made while answering a listToolFiles call. The ranker issues it as an
// internal request, which skips the plugin pipeline, so it is recorded on the
// tool call's context and the logging plugin writes it as its own log row.
type MCPDiscoveryRankerCall struct {
	Provider  ModelProvider    // provider that served the call, else the one asked
	Model     string           // model that served the call, else the one asked
	Usage     *BifrostLLMUsage // tokens used, or billed for a failed call; nil when unknown
	StartedAt time.Time
	Latency   time.Duration
	Error     *BifrostError // nil when the call answered
}

// AppendMCPDiscoveryRankerCallOnContext records one discovery ranker call on
// the tool call's context.
func AppendMCPDiscoveryRankerCallOnContext(ctx *BifrostContext, call MCPDiscoveryRankerCall) {
	if ctx == nil {
		return
	}
	calls, _ := ctx.Value(BifrostContextKeyMCPDiscoveryRankerCalls).([]MCPDiscoveryRankerCall)
	ctx.SetValue(BifrostContextKeyMCPDiscoveryRankerCalls, append(slices.Clip(calls), call))
}

// TakeMCPDiscoveryRankerCallsFromContext returns the discovery ranker calls
// recorded on ctx and clears them, so each is logged once.
func TakeMCPDiscoveryRankerCallsFromContext(ctx *BifrostContext) []MCPDiscoveryRankerCall {
	if ctx == nil {
		return nil
	}
	calls, _ := ctx.GetAndSetValue(BifrostContextKeyMCPDiscoveryRankerCalls, nil).([]MCPDiscoveryRankerCall)
	return calls
}

// MCPCodeModeLimits bounds a single code mode execution. A zero field uses its default.
type MCPCodeModeLimits struct {
	MaxSourceBytes  int `json:"max_source_bytes,omitempty"`
	MaxSteps        int `json:"max_steps,omitempty"`
	MaxMemoryBytes  int `json:"max_memory_bytes,omitempty"`
	MaxLogBytes     int `json:"max_log_bytes,omitempty"`
	MaxToolCalls    int `json:"max_tool_calls,omitempty"`
	MaxValueBytes   int `json:"max_value_bytes,omitempty"`
	MaxNestingDepth int `json:"max_nesting_depth,omitempty"`
}

// WithDefaults returns a copy with every zero field set to its default.
func (l MCPCodeModeLimits) WithDefaults() MCPCodeModeLimits {
	orDefault := func(value, fallback int) int {
		if value == 0 {
			return fallback
		}
		return value
	}
	return MCPCodeModeLimits{
		MaxSourceBytes:  orDefault(l.MaxSourceBytes, DefaultCodeModeMaxSourceBytes),
		MaxSteps:        orDefault(l.MaxSteps, DefaultCodeModeMaxSteps),
		MaxMemoryBytes:  orDefault(l.MaxMemoryBytes, DefaultCodeModeMaxMemoryBytes),
		MaxLogBytes:     orDefault(l.MaxLogBytes, DefaultCodeModeMaxLogBytes),
		MaxToolCalls:    orDefault(l.MaxToolCalls, DefaultCodeModeMaxToolCalls),
		MaxValueBytes:   orDefault(l.MaxValueBytes, DefaultCodeModeMaxValueBytes),
		MaxNestingDepth: orDefault(l.MaxNestingDepth, DefaultCodeModeMaxNestingDepth),
	}
}

// Validate rejects limits that cannot be applied safely. Zero fields are valid
// and use their defaults; there is no upper bound except on nesting depth, which
// value conversion recurses through on the goroutine stack.
func (l MCPCodeModeLimits) Validate() error {
	for _, field := range []struct {
		name  string
		value int
	}{
		{"max_source_bytes", l.MaxSourceBytes},
		{"max_steps", l.MaxSteps},
		{"max_memory_bytes", l.MaxMemoryBytes},
		{"max_log_bytes", l.MaxLogBytes},
		{"max_tool_calls", l.MaxToolCalls},
		{"max_value_bytes", l.MaxValueBytes},
		{"max_nesting_depth", l.MaxNestingDepth},
	} {
		if field.value < 0 {
			return fmt.Errorf("code mode limit %s must not be negative", field.name)
		}
	}
	if l.MaxValueBytes != 0 && l.MaxValueBytes < MinCodeModeValueBytes {
		return fmt.Errorf("code mode limit max_value_bytes must be at least %d", MinCodeModeValueBytes)
	}
	if l.MaxNestingDepth > MaxCodeModeNestingDepth {
		return fmt.Errorf("code mode limit max_nesting_depth must be at most %d", MaxCodeModeNestingDepth)
	}
	return nil
}

// UnmarshalJSON implements json.Unmarshaler so that tool_execution_timeout treats
// bare integers as seconds (matching the schema description and user expectation)
// rather than the nanosecond interpretation used by the underlying Duration type.
func (c *MCPToolManagerConfig) UnmarshalJSON(data []byte) error {
	// Use an alias to avoid infinite recursion, then fix up ToolExecutionTimeout.
	type alias MCPToolManagerConfig
	aux := &struct {
		ToolExecutionTimeout *json.RawMessage `json:"tool_execution_timeout,omitempty"`
		*alias
	}{alias: (*alias)(c)}

	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}

	if aux.ToolExecutionTimeout == nil {
		return nil
	}

	raw := *aux.ToolExecutionTimeout
	// If it's a quoted string, delegate to the normal Duration parser ("30s", "2m", etc.)
	if len(raw) > 0 && raw[0] == '"' {
		return json.Unmarshal(raw, &c.ToolExecutionTimeout)
	}

	// Bare integer: treat as seconds (not nanoseconds).
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return fmt.Errorf("invalid tool_execution_timeout: expected a duration string (e.g. \"30s\") or integer seconds: %w", err)
	}
	c.ToolExecutionTimeout = Duration(time.Duration(n) * time.Second)
	return nil
}

const (
	DefaultMaxAgentDepth        = 10
	DefaultToolExecutionTimeout = 30 * time.Second

	// Byte bounds on forwarded instructions. A gateway aggregating tens of upstreams can
	// otherwise hand every caller an unbounded prefix, which on the inference path is billed
	// on every request.
	DefaultMaxInstructionsPerClient = 4096
	DefaultMaxInstructionsTotal     = 16384

	// MaxMCPClientDescriptionLength bounds an MCP client's description in characters (runes), as JSON Schema's maxLength counts. It is sent to the
	// model in the code mode catalogue on every request that reaches the client, so it stays one line.
	MaxMCPClientDescriptionLength = 200

	DefaultCodeModeMaxSourceBytes  = 64 << 10
	DefaultCodeModeMaxSteps        = 1_000_000
	DefaultCodeModeMaxMemoryBytes  = 64 << 20
	DefaultCodeModeMaxLogBytes     = 64 << 10
	DefaultCodeModeMaxToolCalls    = 64
	DefaultCodeModeMaxValueBytes   = 1 << 20
	DefaultCodeModeMaxNestingDepth = 64

	MinCodeModeValueBytes   = 1 << 10 // Tool results need room for framing overhead
	MaxCodeModeNestingDepth = 1000    // Value conversion recurses once per level on the goroutine stack
)

// CodeModeBindingLevel defines how tools are exposed in the VFS for code execution
type CodeModeBindingLevel string

const (
	CodeModeBindingLevelServer CodeModeBindingLevel = "server"
	CodeModeBindingLevelTool   CodeModeBindingLevel = "tool"
)

// MCPServerInstructions is one upstream's instructions, labeled with the client it came from.
type MCPServerInstructions struct {
	ClientName   string `json:"client_name"`
	Instructions string `json:"instructions"`
	// MaxLength is this server's own byte cap; 0 defers to the global one.
	MaxLength int `json:"max_length,omitempty"`
}

// MCP protocol versions an upstream connection can be capped at.
const (
	MCPMaxProtocolVersionAuto  = "auto" // newest version Bifrost supports
	MCPProtocolVersion20260728 = mcp.ProtocolVersion20260728
	MCPProtocolVersion20251125 = mcp.ProtocolVersion20251125
	MCPProtocolVersion20250618 = mcp.ProtocolVersion20250618
)

// MCPMaxProtocolVersions lists the values a max protocol version can be set to, newest first.
var MCPMaxProtocolVersions = []string{MCPMaxProtocolVersionAuto, MCPProtocolVersion20260728, MCPProtocolVersion20251125, MCPProtocolVersion20250618}

// IsValidMCPMaxProtocolVersion reports whether v is "" (use the default) or one of MCPMaxProtocolVersions.
func IsValidMCPMaxProtocolVersion(v string) bool {
	return v == "" || slices.Contains(MCPMaxProtocolVersions, v)
}

// ValidateMCPMaxProtocolVersion rejects a value IsValidMCPMaxProtocolVersion does not accept, naming field.
func ValidateMCPMaxProtocolVersion(field, v string) error {
	if IsValidMCPMaxProtocolVersion(v) {
		return nil
	}
	return fmt.Errorf("%s must be one of %s, got %q", field, strings.Join(MCPMaxProtocolVersions, ", "), v)
}

// MCPProtocolVersionsUpTo returns the protocol versions the SDK implements at or below maxVersion,
// newest first, or nil when maxVersion is "", "auto" or invalid (uncapped).
func MCPProtocolVersionsUpTo(maxVersion string) []string {
	if maxVersion == "" || maxVersion == MCPMaxProtocolVersionAuto || !IsValidMCPMaxProtocolVersion(maxVersion) {
		return nil
	}
	versions := make([]string, 0, len(mcp.ValidProtocolVersions))
	for _, v := range mcp.ValidProtocolVersions {
		if v <= maxVersion {
			versions = append(versions, v)
		}
	}
	return versions
}

// MCPAllowsClientMetadataDocuments reports whether a server capped at maxVersion offers Client ID
// Metadata Documents, which arrived in 2025-11-25.
func MCPAllowsClientMetadataDocuments(maxVersion string) bool {
	versions := MCPProtocolVersionsUpTo(maxVersion)
	return versions == nil || versions[0] >= MCPProtocolVersion20251125
}

// MCPAuthType defines the authentication type for MCP connections
type MCPAuthType string

const (
	MCPAuthTypeNone              MCPAuthType = "none"               // No authentication
	MCPAuthTypeHeaders           MCPAuthType = "headers"            // Header-based authentication (API keys, etc.)
	MCPAuthTypeOauth             MCPAuthType = "oauth"              // OAuth 2.0 authentication (server-level, admin authenticates once)
	MCPAuthTypePerUserOauth      MCPAuthType = "per_user_oauth"     // Per-user OAuth 2.0 authentication (each user authenticates individually)
	MCPAuthTypePerUserHeaders    MCPAuthType = "per_user_headers"   // Per-user header authentication (each user submits API keys / signed tokens; admin declares the required key names via PerUserHeaderKeys)
	MCPAuthTypeClientCredentials MCPAuthType = "client_credentials" // Shared OAuth client_credentials grant with pre-registered credentials (MCP OAuth Client Credentials extension)
	MCPAuthTypeAWSSigV4          MCPAuthType = "aws_sigv4"          // Every request signed with AWS SigV4 using Bifrost's own AWS identity (default chain, optionally an assumed role)
	MCPAuthTypeTokenExchange     MCPAuthType = "token_exchange"     // Delegated token exchange: the caller's identity-provider token is exchanged for a short-lived upstream token scoped to this server's audience; requires user-identity authentication to be available
)

// IsPerUser reports whether callers of a client with this auth type
// authenticate individually, each with a credential of their own, as opposed
// to every caller riding one shared credential the admin set up. These are
// the auth types that can carry per-user discoveries (PerUserDiscovery), since
// only they have a per-caller credential to discover with.
func (t MCPAuthType) IsPerUser() bool {
	switch t {
	case MCPAuthTypePerUserOauth, MCPAuthTypePerUserHeaders, MCPAuthTypeTokenExchange:
		return true
	}
	return false
}

// MCPTokenExchangeConfig configures delegated token exchange for one MCP
// client (AuthType == token_exchange): which resource the exchanged token
// must be scoped to, and the identity-provider application authorized to
// perform the exchange for that resource. The endpoint and grant shape are
// not configured here — they come from the deployment's identity-provider
// integration at exchange time.
type MCPTokenExchangeConfig struct {
	// Audience is the resource identifier the identity provider scopes the
	// exchanged token to (e.g. "api://jira-mcp"). Required.
	Audience string `json:"audience"`
	// ClientID identifies the identity-provider application authorized to
	// perform exchanges for this audience — typically a dedicated
	// registration carrying the token-exchange (or on-behalf-of) grant,
	// separate from the SSO login application. Required unless
	// UseIdPCredentials is true, in which case this is ignored and the
	// SSO login application's own client ID is used instead. Supports
	// env./vault. references.
	ClientID *SecretVar `json:"client_id,omitempty"`
	// ClientSecret authenticates the exchange application. Omit for public
	// clients. Ignored when UseIdPCredentials is true. Supports env./vault.
	// references.
	ClientSecret *SecretVar `json:"client_secret,omitempty"`
	// UseIdPCredentials, when true (implied by the id_jag profile), performs
	// the exchange using the SSO login application's own client ID/secret
	// (from the deployment's configured identity-provider integration)
	// instead of ClientID / ClientSecret above, which are then ignored. Some providers require
	// this: Microsoft Entra ID's on-behalf-of grant only accepts an
	// assertion whose audience matches the exchanging application, and
	// Bifrost's own SSO login flow always requests a token self-audienced
	// to the SSO application — so for Entra, a dedicated exchange
	// application distinct from the SSO login app can never receive a
	// usable assertion, and this must be true. Providers with a
	// standalone RFC 8693 token-exchange grant (Okta, Auth0, Keycloak)
	// aren't bound by that constraint; a dedicated exchange application is
	// recommended for those, so this defaults to false.
	UseIdPCredentials bool `json:"use_idp_credentials,omitempty"`
	// Scopes optionally narrows the exchanged token; joined into the OAuth
	// scope parameter. Include "offline_access" (where the identity provider
	// supports it) to have exchanges issue refresh tokens, which keeps the
	// retained admin discovery credential self-renewing instead of flipping
	// to needs_reauth when it expires.
	Scopes []string `json:"scopes,omitempty"`
	// AuthorizationServerURL optionally overrides where the exchange request
	// is sent, for identity providers that bind an audience to a specific
	// authorization server distinct from the one used for SSO login (e.g.
	// Okta's per-resource Custom Authorization Servers). When empty, the
	// exchange is sent to the deployment's SSO login issuer, which is
	// correct for providers with a single tenant-wide token endpoint (Entra,
	// Auth0).
	AuthorizationServerURL *string `json:"authorization_server_url,omitempty"`

	// Profile selects how the upstream token is obtained: "" (direct) has the
	// identity provider issue it; any other value is performed by a
	// TokenExchangeProfile registered for that name. See IsIDJAG.
	Profile string `json:"profile,omitempty"`
	// The fields below configure the id_jag profile.
	Resource              string     `json:"resource,omitempty"`                // resource indicator sent to the IdP; omitted when empty
	ResourceTokenEndpoint *string    `json:"resource_token_endpoint,omitempty"` // upstream AS token endpoint; default discovered
	ResourceClientID      *SecretVar `json:"resource_client_id,omitempty"`      // Bifrost's client at the upstream AS
	ResourceClientSecret  *SecretVar `json:"resource_client_secret,omitempty"`  // omit for a public client
	// private_key_jwt at the upstream AS instead of a secret
	ResourcePrivateKey       *SecretVar `json:"resource_private_key,omitempty"`       // PEM RSA or EC key signing the client assertion
	ResourceKeyID            string     `json:"resource_key_id,omitempty"`            // kid header of the client assertion
	ResourceSigningAlgorithm string     `json:"resource_signing_algorithm,omitempty"` // default RS256; see OAuthSigningAlgorithms
	// Assertion aud; default the upstream token endpoint (Okta, Entra). Set the issuer for servers that require it.
	ResourceAssertionAudience string `json:"resource_assertion_audience,omitempty"`
	// How resource_client_secret is sent: client_secret_basic or client_secret_post; empty follows discovery, else Basic.
	ResourceClientAuthMethod string `json:"resource_client_auth_method,omitempty"`
}

// How a client secret is sent to a token endpoint (UpstreamClientAuth.Method).
const (
	ClientSecretBasic = "client_secret_basic"
	ClientSecretPost  = "client_secret_post"
)

// Token-exchange profiles (MCPTokenExchangeConfig.Profile).
const (
	TokenExchangeProfileDirect = ""
	TokenExchangeProfileIDJAG  = "id_jag"
)

// IsIDJAG reports whether the config uses the Cross App Access (ID-JAG)
// profile: the identity provider issues an identity assertion for Audience,
// which the upstream's own authorization server exchanges for its token with
// the jwt-bearer grant.
func (c *MCPTokenExchangeConfig) IsIDJAG() bool {
	return c != nil && c.Profile == TokenExchangeProfileIDJAG
}

// ExchangesAsSSOApplication reports whether leg one authenticates as the SSO
// login application. Always true for id_jag: the identity provider accepts the
// user's sign-in token only from the app it was issued to, so a dedicated
// exchange application cannot work there.
func (c *MCPTokenExchangeConfig) ExchangesAsSSOApplication() bool {
	return c != nil && (c.UseIdPCredentials || c.IsIDJAG())
}

// ResourceTokenEndpointURL returns the trimmed resource_token_endpoint, or ""
// when unset.
func (c *MCPTokenExchangeConfig) ResourceTokenEndpointURL() string {
	if c == nil || c.ResourceTokenEndpoint == nil {
		return ""
	}
	return strings.TrimSpace(*c.ResourceTokenEndpoint)
}

// ValidateProfile checks the profile name and the fields the id_jag profile
// needs. The direct profile's own requirements are validated by callers.
func (c *MCPTokenExchangeConfig) ValidateProfile() error {
	if c == nil {
		return nil
	}
	switch c.Profile {
	case TokenExchangeProfileDirect:
		return nil
	case TokenExchangeProfileIDJAG:
		if strings.TrimSpace(c.ResourceClientID.GetValue()) == "" && !c.ResourceClientID.IsFromSecret() {
			return fmt.Errorf("token_exchange.resource_client_id is required for the id_jag profile")
		}
		if endpoint := c.ResourceTokenEndpointURL(); endpoint != "" && !IsHTTPSOrLoopbackURL(endpoint) {
			return fmt.Errorf("token_exchange.resource_token_endpoint must be an https URL")
		}
		return c.validateResourceClientAuth()
	}
	return fmt.Errorf("token_exchange.profile must be empty or %q", TokenExchangeProfileIDJAG)
}

// UsesResourcePrivateKey reports whether Bifrost authenticates to the upstream
// authorization server with private_key_jwt rather than a client secret.
func (c *MCPTokenExchangeConfig) UsesResourcePrivateKey() bool {
	return c != nil && c.ResourceClientAuth().UsesPrivateKey()
}

// ResourceClientAuth returns how Bifrost authenticates at the upstream
// authorization server for the id_jag profile.
func (c *MCPTokenExchangeConfig) ResourceClientAuth() UpstreamClientAuth {
	return UpstreamClientAuth{
		ClientID:          c.ResourceClientID,
		ClientSecret:      c.ResourceClientSecret,
		Method:            c.ResourceClientAuthMethod,
		PrivateKey:        c.ResourcePrivateKey,
		KeyID:             c.ResourceKeyID,
		SigningAlgorithm:  c.ResourceSigningAlgorithm,
		AssertionAudience: c.ResourceAssertionAudience,
	}
}

// validateResourceClientAuth checks the upstream client authentication: a
// secret or a private key, never both, and key settings only with a key.
func (c *MCPTokenExchangeConfig) validateResourceClientAuth() error {
	return c.ResourceClientAuth().validate(upstreamClientAuthFields{
		block: "token_exchange", secret: "resource_client_secret", key: "resource_private_key", method: "resource_client_auth_method",
		keyID: "resource_key_id", alg: "resource_signing_algorithm", audience: "resource_assertion_audience",
	})
}

// UpstreamClientAuth is how Bifrost authenticates as an OAuth client at an
// upstream token endpoint: a client secret, or a private key signing an RFC 7523
// §2.2 client assertion (private_key_jwt).
type UpstreamClientAuth struct {
	ClientID          *SecretVar
	ClientSecret      *SecretVar
	Method            string // ClientSecretBasic or ClientSecretPost; empty follows the server's metadata, else Basic
	PrivateKey        *SecretVar
	KeyID             string
	SigningAlgorithm  string
	AssertionAudience string // empty: the token endpoint
}

// UsesPrivateKey reports whether a private key, not a secret, authenticates the client.
func (a UpstreamClientAuth) UsesPrivateKey() bool {
	return strings.TrimSpace(a.PrivateKey.GetValue()) != "" || a.PrivateKey.IsFromSecret()
}

// HasSecret reports whether a client secret is set. A whitespace-only value is not.
func (a UpstreamClientAuth) HasSecret() bool {
	return strings.TrimSpace(a.ClientSecret.GetValue()) != "" || a.ClientSecret.IsFromSecret()
}

// upstreamClientAuthFields names a config block's client authentication fields for error messages.
type upstreamClientAuthFields struct {
	block, secret, key, method, keyID, alg, audience string
}

// validate checks a secret or a private key, never both, and key settings only with a key.
func (a UpstreamClientAuth) validate(f upstreamClientAuthFields) error {
	hasSecret := a.HasSecret()
	if a.UsesPrivateKey() {
		if hasSecret {
			return fmt.Errorf("%s: set either %s or %s, not both", f.block, f.secret, f.key)
		}
		if a.Method != "" {
			return fmt.Errorf("%s.%s applies to %s, not %s", f.block, f.method, f.secret, f.key)
		}
	} else if a.KeyID != "" || a.SigningAlgorithm != "" || a.AssertionAudience != "" {
		return fmt.Errorf("%s.%s, %s and %s require %s", f.block, f.keyID, f.alg, f.audience, f.key)
	}
	switch a.Method {
	case "", ClientSecretBasic, ClientSecretPost:
	default:
		return fmt.Errorf("%s.%s must be empty, %q or %q", f.block, f.method, ClientSecretBasic, ClientSecretPost)
	}
	if a.Method != "" && !hasSecret {
		return fmt.Errorf("%s.%s requires %s", f.block, f.method, f.secret)
	}
	if aud := strings.TrimSpace(a.AssertionAudience); aud != "" && !IsHTTPSOrLoopbackURL(aud) {
		return fmt.Errorf("%s.%s must be an https URL", f.block, f.audience)
	}
	if alg := a.SigningAlgorithm; alg != "" && !slices.Contains(OAuthSigningAlgorithms, alg) {
		return fmt.Errorf("%s.%s must be one of %s", f.block, f.alg, strings.Join(OAuthSigningAlgorithms, ", "))
	}
	return nil
}

// MCPClientCredentialsConfig configures auth_type client_credentials: Bifrost
// obtains a shared access token with the OAuth client_credentials grant, using
// credentials registered with the upstream's authorization server out of band
// (MCP OAuth Client Credentials extension). TokenURL, AuthMethod and
// SigningAlgorithm are filled in on save from discovery when left empty, so later
// token requests never depend on what the upstream advertises.
type MCPClientCredentialsConfig struct {
	TokenURL          string     `json:"token_url,omitempty"`          // discovered on save when empty
	ClientID          *SecretVar `json:"client_id,omitempty"`          // required
	ClientSecret      *SecretVar `json:"client_secret,omitempty"`      // or PrivateKey, never both
	AuthMethod        string     `json:"auth_method,omitempty"`        // client_secret_basic or client_secret_post; empty follows the server
	PrivateKey        *SecretVar `json:"private_key,omitempty"`        // PEM RSA or EC key signing the client assertion
	KeyID             string     `json:"key_id,omitempty"`             // kid header of the client assertion
	SigningAlgorithm  string     `json:"signing_algorithm,omitempty"`  // empty: chosen from the key on save
	AssertionAudience string     `json:"assertion_audience,omitempty"` // aud of the client assertion; empty: token_url
	Scopes            []string   `json:"scopes,omitempty"`
	Resource          *string    `json:"resource,omitempty"` // RFC 8707 resource indicator; nil: the server URL, "": omitted
	Audience          string     `json:"audience,omitempty"` // non-standard audience parameter (Auth0); empty: not sent
}

// ClientAuth returns how Bifrost authenticates at the token endpoint.
func (c *MCPClientCredentialsConfig) ClientAuth() UpstreamClientAuth {
	return UpstreamClientAuth{
		ClientID:          c.ClientID,
		ClientSecret:      c.ClientSecret,
		Method:            c.AuthMethod,
		PrivateKey:        c.PrivateKey,
		KeyID:             c.KeyID,
		SigningAlgorithm:  c.SigningAlgorithm,
		AssertionAudience: c.AssertionAudience,
	}
}

// Validate checks the block without network access: a client ID, exactly one of a
// secret or a key, key settings only with a key, and an https token_url when set.
func (c *MCPClientCredentialsConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("client_credentials is required for client_credentials auth type")
	}
	auth := c.ClientAuth()
	if !c.ClientID.IsSet() {
		return fmt.Errorf("client_credentials.client_id is required")
	}
	if !auth.HasSecret() && !auth.UsesPrivateKey() {
		return fmt.Errorf("client_credentials: set client_secret or private_key")
	}
	if err := auth.validate(upstreamClientAuthFields{
		block: "client_credentials", secret: "client_secret", key: "private_key", method: "auth_method",
		keyID: "key_id", alg: "signing_algorithm", audience: "assertion_audience",
	}); err != nil {
		return err
	}
	if u := strings.TrimSpace(c.TokenURL); u != "" && !IsHTTPSOrLoopbackURL(u) {
		return fmt.Errorf("client_credentials.token_url must be an https URL")
	}
	for i, scope := range c.Scopes {
		if strings.TrimSpace(scope) == "" || strings.ContainsAny(scope, " \t\n") {
			return fmt.Errorf("client_credentials.scopes[%d] must be a single non-empty scope", i)
		}
	}
	return nil
}

// ResourceFor returns the resource indicator to send for an MCP server at
// serverURL: the configured one, or serverURL when unset. "" means none.
func (c *MCPClientCredentialsConfig) ResourceFor(serverURL string) string {
	if c.Resource != nil {
		return strings.TrimSpace(*c.Resource)
	}
	return serverURL
}

// Redacted returns a copy with the client ID, secret and key masked.
func (c *MCPClientCredentialsConfig) Redacted() *MCPClientCredentialsConfig {
	if c == nil {
		return nil
	}
	cfg := *c
	cfg.ClientID = c.ClientID.Redacted()
	cfg.ClientSecret = c.ClientSecret.Redacted()
	cfg.PrivateKey = c.PrivateKey.Redacted()
	cfg.Scopes = slices.Clone(c.Scopes)
	return &cfg
}

// KeepMaskedFrom replaces each masked credential in c with existing's stored one,
// so an update that sends back what a read returned keeps the stored values.
func (c *MCPClientCredentialsConfig) KeepMaskedFrom(existing *MCPClientCredentialsConfig) {
	if c == nil || existing == nil {
		return
	}
	if c.ClientID.IsMaskedPlaceholder() {
		c.ClientID = existing.ClientID
	}
	if c.ClientSecret.IsMaskedPlaceholder() {
		c.ClientSecret = existing.ClientSecret
	}
	if c.PrivateKey.IsMaskedPlaceholder() {
		c.PrivateKey = existing.PrivateKey
	}
}

// Equal reports whether c and o hold the same settings.
func (c *MCPClientCredentialsConfig) Equal(o *MCPClientCredentialsConfig) bool {
	if c == nil || o == nil {
		return c == o
	}
	resource := func(r *string) string {
		if r == nil {
			return "\x00"
		}
		return *r
	}
	return c.TokenURL == o.TokenURL && c.ClientID.Equals(o.ClientID) && c.ClientSecret.Equals(o.ClientSecret) &&
		c.AuthMethod == o.AuthMethod && c.PrivateKey.Equals(o.PrivateKey) && c.KeyID == o.KeyID &&
		c.SigningAlgorithm == o.SigningAlgorithm && c.AssertionAudience == o.AssertionAudience &&
		slices.Equal(c.Scopes, o.Scopes) && resource(c.Resource) == resource(o.Resource) && c.Audience == o.Audience
}

// TargetChangedFrom reports whether c sends the credential somewhere other than
// existing does: another token endpoint, or another assertion audience. An empty
// token_url counts as a change, since it is discovered again.
func (c *MCPClientCredentialsConfig) TargetChangedFrom(existing *MCPClientCredentialsConfig) bool {
	if c == nil || existing == nil {
		return false
	}
	return strings.TrimSpace(c.TokenURL) != strings.TrimSpace(existing.TokenURL) ||
		strings.TrimSpace(c.AssertionAudience) != strings.TrimSpace(existing.AssertionAudience)
}

// DefaultAWSSigV4Service is the SigV4 signing name of Amazon Bedrock AgentCore, used
// when an aws_sigv4 block names no service.
const DefaultAWSSigV4Service = "bedrock-agentcore"

// AllowedAWSSigV4Services are the signing names an aws_sigv4 MCP client may sign for:
// the AWS services that host MCP servers or HTTP APIs. Any other service would let
// whoever registers an MCP client call that AWS API as Bifrost's own identity.
var AllowedAWSSigV4Services = []string{DefaultAWSSigV4Service, "aws-mcp", "lambda", "execute-api"}

var (
	awsRegionPattern      = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	awsRoleARNPattern     = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/[\w+=,.@/-]+$`)
	awsSessionNamePattern = regexp.MustCompile(`^[\w+=,.@-]{2,64}$`)
)

// MCPAWSSigV4Config configures auth_type aws_sigv4: Bifrost signs every request to
// the MCP server with SigV4, using the AWS identity it runs as (environment, Pod
// Identity, IRSA, instance profile), optionally assuming RoleARN first.
type MCPAWSSigV4Config struct {
	Region      *SecretVar `json:"region"`                 // signing region, required
	Service     string     `json:"service,omitempty"`      // signing name; empty: bedrock-agentcore
	RoleARN     *SecretVar `json:"role_arn,omitempty"`     // role to assume before signing
	ExternalID  *SecretVar `json:"external_id,omitempty"`  // sts:ExternalId of the AssumeRole call
	SessionName *SecretVar `json:"session_name,omitempty"` // role session name; empty: bifrost-session
}

// SigningService returns the service requests are signed for.
func (c *MCPAWSSigV4Config) SigningService() string {
	if service := strings.TrimSpace(c.Service); service != "" {
		return service
	}
	return DefaultAWSSigV4Service
}

// Validate checks the block without network access. A value held in a secret reference
// is checked as it resolves.
func (c *MCPAWSSigV4Config) Validate() error {
	if c == nil {
		return fmt.Errorf("aws_sigv4 is required for aws_sigv4 auth type")
	}
	if !awsRegionPattern.MatchString(strings.TrimSpace(c.Region.GetValue())) {
		if c.Region.IsFromSecret() {
			return fmt.Errorf("aws_sigv4.region references %s, which does not resolve to an AWS region", c.Region.GetRawRef())
		}
		return fmt.Errorf("aws_sigv4.region must be an AWS region such as us-east-1")
	}
	if !slices.Contains(AllowedAWSSigV4Services, c.SigningService()) {
		return fmt.Errorf("aws_sigv4.service must be one of %s", strings.Join(AllowedAWSSigV4Services, ", "))
	}
	hasRole := c.RoleARN.IsSet()
	if hasRole && !awsRoleARNPattern.MatchString(strings.TrimSpace(c.RoleARN.GetValue())) {
		if c.RoleARN.IsFromSecret() {
			return fmt.Errorf("aws_sigv4.role_arn references %s, which does not resolve to an IAM role ARN", c.RoleARN.GetRawRef())
		}
		return fmt.Errorf("aws_sigv4.role_arn must be an IAM role ARN such as arn:aws:iam::123456789012:role/name")
	}
	if c.ExternalID.IsSet() && !hasRole {
		return fmt.Errorf("aws_sigv4.external_id requires role_arn")
	}
	if c.SessionName.IsSet() {
		if !hasRole {
			return fmt.Errorf("aws_sigv4.session_name requires role_arn")
		}
		if !awsSessionNamePattern.MatchString(strings.TrimSpace(c.SessionName.GetValue())) {
			return fmt.Errorf("aws_sigv4.session_name must be 2 to 64 letters, digits or +=,.@_- characters")
		}
	}
	return nil
}

// Equal reports whether c and o hold the same settings.
func (c *MCPAWSSigV4Config) Equal(o *MCPAWSSigV4Config) bool {
	if c == nil || o == nil {
		return c == o
	}
	return c.Region.Equals(o.Region) && c.SigningService() == o.SigningService() && c.RoleARN.Equals(o.RoleARN) &&
		c.ExternalID.Equals(o.ExternalID) && c.SessionName.Equals(o.SessionName)
}

// Redacted returns a copy for an API response. The external ID is always masked; the
// other fields are identifiers and read back as set unless held in an env or vault
// reference.
func (c *MCPAWSSigV4Config) Redacted() *MCPAWSSigV4Config {
	if c == nil {
		return nil
	}
	cfg := *c
	cfg.Region = c.Region.RedactedIfSecret()
	cfg.RoleARN = c.RoleARN.RedactedIfSecret()
	cfg.ExternalID = c.ExternalID.Redacted()
	cfg.SessionName = c.SessionName.RedactedIfSecret()
	return &cfg
}

// KeepMaskedFrom replaces each masked value in c with existing's stored one, so an
// update that sends back what a read returned keeps the stored references.
func (c *MCPAWSSigV4Config) KeepMaskedFrom(existing *MCPAWSSigV4Config) {
	if c == nil || existing == nil {
		return
	}
	if c.Region.IsMaskedPlaceholder() {
		c.Region = existing.Region
	}
	if c.RoleARN.IsMaskedPlaceholder() {
		c.RoleARN = existing.RoleARN
	}
	if c.ExternalID.IsMaskedPlaceholder() {
		c.ExternalID = existing.ExternalID
	}
	if c.SessionName.IsMaskedPlaceholder() {
		c.SessionName = existing.SessionName
	}
}

// CheckAWSSigV4Headers refuses a configured header, or a header callers may
// forward, that the SigV4 signer sets on an aws_sigv4 client.
func CheckAWSSigV4Headers(headers map[string]SecretVar, allowedExtraHeaders WhiteList) error {
	for name := range headers {
		if IsAWSSigV4ReservedHeader(name) {
			return fmt.Errorf("header %q is set by the SigV4 signer and cannot be configured", name)
		}
	}
	for _, name := range allowedExtraHeaders {
		if IsAWSSigV4ReservedHeader(name) {
			return fmt.Errorf("allowed_extra_headers cannot include %q: it is set by the SigV4 signer", name)
		}
	}
	return nil
}

// IsAWSSigV4ReservedHeader reports whether a header is set by the SigV4 signer, so an
// aws_sigv4 client may neither configure it nor accept it from a caller.
func IsAWSSigV4ReservedHeader(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == "authorization" || strings.HasPrefix(lower, "x-amz-")
}

// IsHTTPSOrLoopbackURL reports whether raw is an https URL, or plain http on a
// loopback host for local testing. It checks only the URL: whether the host may
// be dialed is decided by the OAuth client's private-target guard.
func IsHTTPSOrLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return isLoopbackHost(u.Hostname())
	}
	return false
}

// DiffersFrom reports whether resolved's fields differ from c's, comparing
// audience, client_id, client_secret, authorization_server_url, and scopes
// (order-insensitive). Callers pass a fully-resolved value for resolved —
// e.g. the update-MCP-client API's redacted-value-preserve merge, or a
// config.json sync's "file value if declared, else keep stored" merge —
// not a raw partial declaration. A nil receiver always differs from a
// non-nil resolved value (first token_exchange config ever set on this
// client); resolved == nil never differs (nothing to compare against).
func (c *MCPTokenExchangeConfig) DiffersFrom(resolved *MCPTokenExchangeConfig) bool {
	if resolved == nil {
		return false
	}
	if c == nil {
		return true
	}
	if c.Audience != resolved.Audience {
		return true
	}
	if c.UseIdPCredentials != resolved.UseIdPCredentials {
		return true
	}
	if !c.ClientID.Equals(resolved.ClientID) {
		return true
	}
	if !c.ClientSecret.Equals(resolved.ClientSecret) {
		return true
	}
	existingURL, resolvedURL := "", ""
	if c.AuthorizationServerURL != nil {
		existingURL = *c.AuthorizationServerURL
	}
	if resolved.AuthorizationServerURL != nil {
		resolvedURL = *resolved.AuthorizationServerURL
	}
	if existingURL != resolvedURL {
		return true
	}
	if c.Profile != resolved.Profile || c.Resource != resolved.Resource ||
		!c.ResourceClientID.Equals(resolved.ResourceClientID) || !c.ResourceClientSecret.Equals(resolved.ResourceClientSecret) ||
		!c.ResourcePrivateKey.Equals(resolved.ResourcePrivateKey) || c.ResourceKeyID != resolved.ResourceKeyID ||
		c.ResourceSigningAlgorithm != resolved.ResourceSigningAlgorithm ||
		c.ResourceAssertionAudience != resolved.ResourceAssertionAudience || c.ResourceClientAuthMethod != resolved.ResourceClientAuthMethod ||
		c.ResourceTokenEndpointURL() != resolved.ResourceTokenEndpointURL() {
		return true
	}
	existingScopes := slices.Clone(c.Scopes)
	resolvedScopes := slices.Clone(resolved.Scopes)
	slices.Sort(existingScopes)
	slices.Sort(resolvedScopes)
	return !slices.Equal(existingScopes, resolvedScopes)
}

// MCPClientConfig defines tool filtering for an MCP client.
type MCPClientConfig struct {
	ID                string            `json:"client_id"`                     // Client ID
	Name              string            `json:"name"`                          // Client name
	Description       string            `json:"description,omitempty"`         // What the server is for, shown to models in the code mode catalogue
	EndpointSlug      string            `json:"endpoint_slug"`                 // URL-safe, immutable; serves /mcp/<slug>
	IsCodeModeClient  bool              `json:"is_code_mode_client"`           // Whether the client is a code mode client
	ConnectionType    MCPConnectionType `json:"connection_type"`               // How to connect (HTTP, STDIO, SSE, or InProcess)
	ConnectionString  *SecretVar        `json:"connection_string,omitempty"`   // HTTP or SSE URL (required for HTTP or SSE connections)
	StdioConfig       *MCPStdioConfig   `json:"stdio_config,omitempty"`        // STDIO configuration (required for STDIO connections)
	TLSConfig         *MCPTLSConfig     `json:"tls_config,omitempty"`          // TLS configuration for HTTP/SSE connections
	OpenAPIConfig     *MCPOpenAPIConfig `json:"openapi_config,omitempty"`      // Spec source, upstream base URL and credentials (required for OpenAPI connections)
	AuthType          MCPAuthType       `json:"auth_type"`                     // Authentication type (none, headers, or oauth)
	OauthConfigID     *string           `json:"oauth_config_id,omitempty"`     // OAuth config ID (references oauth_configs table)
	OauthClientID     *SecretVar        `json:"oauth_client_id,omitempty"`     // Redacted OAuth client ID (populated on GET, not stored here)
	OauthClientSecret *SecretVar        `json:"oauth_client_secret,omitempty"` // Redacted OAuth client secret (populated on GET, not stored here)
	// The remaining OAuth fields are populated on GET (not stored here) so the
	// full oauth_config, not just client_id/client_secret, can be reviewed and
	// edited without a separate lookup.
	OauthAuthorizeURL    string               `json:"oauth_authorize_url,omitempty"`
	OauthTokenURL        string               `json:"oauth_token_url,omitempty"`
	OauthRegistrationURL string               `json:"oauth_registration_url,omitempty"`
	OauthScopes          []string             `json:"oauth_scopes,omitempty"`
	OauthResource        string               `json:"oauth_resource,omitempty"`
	State                string               `json:"state,omitempty"`   // Connection state (connected, disconnected, error)
	Headers              map[string]SecretVar `json:"headers,omitempty"` // Headers to send with the request (for headers auth type)
	// PerUserHeaderKeys lists the header *names* each caller must supply for
	// MCPAuthTypePerUserHeaders clients. Admin-declared schema only — the
	// values live per-user in the mcp_per_user_header_credentials table and
	// are resolved at call time. Names in this list are stripped from
	// utils.StaticConfigHeaders so admin-set values in `Headers` with the
	// same name cannot leak through the plugin gate. Required (non-empty)
	// when AuthType == per_user_headers; ignored otherwise.
	PerUserHeaderKeys []string `json:"per_user_header_keys,omitempty"`
	// TokenExchange scopes delegated token exchange. Required (with a
	// non-empty Audience) when AuthType == token_exchange; ignored otherwise.
	TokenExchange *MCPTokenExchangeConfig `json:"token_exchange,omitempty"`
	// ClientCredentials configures the client_credentials grant. Required when
	// AuthType == client_credentials; ignored otherwise.
	ClientCredentials *MCPClientCredentialsConfig `json:"client_credentials,omitempty"`
	// AWSSigV4 configures SigV4 request signing. Required when AuthType ==
	// aws_sigv4; ignored otherwise.
	AWSSigV4            *MCPAWSSigV4Config `json:"aws_sigv4,omitempty"`
	AllowedExtraHeaders WhiteList          `json:"allowed_extra_headers,omitempty"` // Allowlist of request-level headers that callers may forward to this MCP server at execution time
	InProcessServer     *server.MCPServer  `json:"-"`                               // MCP server instance for in-process connections (Go package only)
	ToolsToExecute      WhiteList          `json:"tools_to_execute,omitempty"`      // Include-only list.
	// ToolsToExecute semantics:
	// - ["*"] => all tools are included
	// - []    => no tools are included (deny-by-default)
	// - nil/omitted => treated as [] (no tools)
	// - ["tool1", "tool2"] => include only the specified tools
	ToolsToAutoExecute WhiteList `json:"tools_to_auto_execute,omitempty"` // Auto-execute list.
	// ToolsToAutoExecute semantics:
	// - ["*"] => all tools are auto-executed
	// - []    => no tools are auto-executed (deny-by-default)
	// - nil/omitted => treated as [] (no tools)
	// - ["tool1", "tool2"] => auto-execute only the specified tools
	// Note: If a tool is in ToolsToAutoExecute but not in ToolsToExecute, it will be skipped.
	PromptsToExpose   WhiteList `json:"prompts_to_expose"`           // Prompt names (unprefixed) served through the gateway; nil = all, [] = none
	ResourcesToExpose WhiteList `json:"resources_to_expose"`         // Resource URIs and URI templates served through the gateway; nil = all, [] = none
	IsPingAvailable   *bool     `json:"is_ping_available,omitempty"` // Whether the MCP server supports ping for health checks (nil/true = ping; false = listTools). Defaults to true.
	// NeedsSessionStickiness controls whether this shared client (auth_type
	// oauth/headers) maintains one persistent connection reused across every
	// caller (true) or connects fresh per call, same model as the per-user
	// auth types, with no persistent connection or background connection
	// checker at all (nil/false, the default for newly created clients).
	// Every client that existed before this field was introduced is
	// explicitly backfilled to true, preserving its exact prior behavior;
	// nil/false only applies to clients created afterward. Only meaningful
	// for ConnectionType == http: SSE has no stateless mode and STDIO needs
	// a persistent subprocess, so both always behave as sticky regardless
	// of this field, and an explicit false is rejected for either at write
	// time. Ignored for per-user auth types (already always per-call
	// regardless).
	NeedsSessionStickiness *bool              `json:"needs_session_stickiness,omitempty"`
	RequirePublicTarget    bool               `json:"require_public_target,omitempty"`   // Server-set: registered without admin auth, so every dial must resolve to a public address
	ToolSyncInterval       time.Duration      `json:"tool_sync_interval,omitempty"`      // Per-client override for tool sync interval (0 = use global; negative values are rejected)
	MaxProtocolVersion     string             `json:"max_protocol_version,omitempty"`    // Per-client cap on the MCP protocol version ("" = use global, "auto" = newest supported)
	ToolExecutionTimeout   time.Duration      `json:"tool_execution_timeout,omitempty"`  // Per-client override for tool execution timeout (0 = use global from tool_manager_config)
	MaxInstructionsLength  int                `json:"max_instructions_length,omitempty"` // Per-client override for the forwarded instruction byte cap (0 = use global from tool_manager_config)
	ToolPricing            map[string]float64 `json:"tool_pricing,omitempty"`            // Tool pricing for each tool (cost per execution)
	Disabled               bool               `json:"disabled"`                          // Whether the client is intentionally disabled (stops connection and workers)
	ConfigHash             string             `json:"-"`                                 // Config hash for reconciliation (not serialized)
	// AllowByDefault opens the client to every caller that has not been assigned it explicitly: all
	// of its tools, with no per-caller configuration. An explicit assignment for a caller decides for
	// that caller instead, including one that grants no tool at all.
	//
	// The wire name used to be allow_on_all_virtual_keys. That key is still read (UnmarshalJSON) and
	// still written (MarshalJSON), so configuration and clients written against it keep working.
	AllowByDefault bool `json:"allow_by_default"`

	// PerUserDiscovery makes each caller's discovery (its tools and the
	// server's instructions, see MCPDiscovery) its own for a client whose
	// callers authenticate individually (per_user_oauth, per_user_headers,
	// token_exchange). Off (the default), every caller is served the
	// discovery made with the retained admin credential, so a tool the
	// upstream only grants some accounts is either visible to everyone or to
	// no one. On, discovery runs with each caller's own credential and is
	// kept per (auth mode, identity, client); the client stores no admin
	// credential and does no admin discovery at all. Rejected for every other
	// auth type, where there is no per-caller credential to discover with.
	// nil means not declared and reads as off; a pointer so an update or a
	// config.json entry that omits it can keep the stored value.
	PerUserDiscovery *bool `json:"per_user_discovery,omitempty"`

	PendingVerification bool `json:"-"` // Server-set: the client still needs its one-time admin sign-in or verification

	// PendingOAuthConfig holds the inline `oauth_config` block declared in
	// config.json for shared-OAuth MCP clients (auth_type == "oauth").
	//
	// Lifecycle: populated by the config.json loader when an entry has
	// AuthType==oauth without an OauthConfigID; persisted on the DB row as
	// TableMCPClient.PendingOAuthConfigJSON; consumed at admin-click time by
	// the initiate-verification endpoint to call InitiateOAuthFlow; cleared
	// by the OAuth callback once oauth_configs.status='authorized'.
	//
	// Mirrors the UI Create-MCP-Client form's `oauth_config` block on the
	// wire — same field set, same optionality (all inner fields can be
	// omitted; discovery + dynamic registration fill them in at admin-click
	// time). Nil for clients whose OAuth has already been authorized.
	// Stored values are plaintext; env-var-reference resolution is not
	// applied to fields inside this block.
	PendingOAuthConfig *OAuth2Config `json:"oauth_config,omitempty"`

	// ServerTypeOnSlug is code mode on the client's own /mcp/<slug>; empty inherits IsCodeModeClient.
	ServerTypeOnSlug MCPServerTypeOnSlug `json:"server_type_on_slug"`
}

// UnmarshalJSON supports Go duration strings (e.g. "10m") for tool_sync_interval and
// tool_execution_timeout. Numeric values are treated as raw nanoseconds for tool_sync_interval
// and as seconds for tool_execution_timeout (matching tool_manager_config behaviour).
//
// It also reads allow_by_default under its earlier name, allow_on_all_virtual_keys; see
// ResolveAllowByDefault for which one decides when both are present.
func (c *MCPClientConfig) UnmarshalJSON(data []byte) error {
	type alias MCPClientConfig
	aux := &struct {
		ToolSyncInterval      *json.Number     `json:"tool_sync_interval,omitempty"`
		ToolExecutionTimeout  *json.RawMessage `json:"tool_execution_timeout,omitempty"`
		AllowByDefault        *bool            `json:"allow_by_default,omitempty"`
		AllowOnAllVirtualKeys *bool            `json:"allow_on_all_virtual_keys,omitempty"`
		*alias
	}{alias: (*alias)(c)}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(aux); err == nil {
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return errors.New("trailing JSON data")
		}
		if aux.ToolSyncInterval != nil {
			dur, parseErr := parseFlexibleDurationField(*aux.ToolSyncInterval, "tool_sync_interval")
			if parseErr != nil {
				return parseErr
			}
			c.ToolSyncInterval = dur
		}
		if aux.ToolExecutionTimeout != nil {
			dur, err := parseToolExecutionTimeoutField(*aux.ToolExecutionTimeout)
			if err != nil {
				return err
			}
			c.ToolExecutionTimeout = dur
		}
		c.AllowByDefault = ResolveAllowByDefault(aux.AllowByDefault, aux.AllowOnAllVirtualKeys)
		return nil
	}

	// Allow Go duration strings while keeping numeric tokens as json.Number.
	// ToolExecutionTimeout uses *json.RawMessage (not *string) so that integer
	// values like 60 remain valid even when tool_sync_interval is a string.
	auxStr := &struct {
		ToolSyncInterval      *string          `json:"tool_sync_interval,omitempty"`
		ToolExecutionTimeout  *json.RawMessage `json:"tool_execution_timeout,omitempty"`
		AllowByDefault        *bool            `json:"allow_by_default,omitempty"`
		AllowOnAllVirtualKeys *bool            `json:"allow_on_all_virtual_keys,omitempty"`
		*alias
	}{alias: (*alias)(c)}
	if err := json.Unmarshal(data, auxStr); err != nil {
		return err
	}
	if auxStr.ToolSyncInterval != nil {
		dur, err := parseFlexibleDurationField(*auxStr.ToolSyncInterval, "tool_sync_interval")
		if err != nil {
			return err
		}
		c.ToolSyncInterval = dur
	}
	if auxStr.ToolExecutionTimeout != nil {
		dur, err := parseToolExecutionTimeoutField(*auxStr.ToolExecutionTimeout)
		if err != nil {
			return err
		}
		c.ToolExecutionTimeout = dur
	}
	c.AllowByDefault = ResolveAllowByDefault(auxStr.AllowByDefault, auxStr.AllowOnAllVirtualKeys)
	return nil
}

// MCPServerTypeOnSlug is whether a client serves its own /mcp/<slug> in code mode. The empty value
// inherits is_code_mode_client and is written as "inherit" on the wire.
type MCPServerTypeOnSlug string

const (
	MCPServerTypeOnSlugInherit  MCPServerTypeOnSlug = ""
	MCPServerTypeOnSlugEnabled  MCPServerTypeOnSlug = "enabled"
	MCPServerTypeOnSlugDisabled MCPServerTypeOnSlug = "disabled"
)

// mcpServerTypeOnSlugInheritWire is the wire value of MCPServerTypeOnSlugInherit.
const mcpServerTypeOnSlugInheritWire = "inherit"

// ParseMCPServerTypeOnSlug converts a server_type_on_slug wire value, refusing an unknown one.
func ParseMCPServerTypeOnSlug(value string) (MCPServerTypeOnSlug, error) {
	switch mode := MCPServerTypeOnSlug(value); mode {
	case mcpServerTypeOnSlugInheritWire:
		return MCPServerTypeOnSlugInherit, nil
	case MCPServerTypeOnSlugEnabled, MCPServerTypeOnSlugDisabled:
		return mode, nil
	}
	return MCPServerTypeOnSlugInherit, fmt.Errorf("invalid server_type_on_slug %q: must be one of %q, %q, %q", value, mcpServerTypeOnSlugInheritWire, MCPServerTypeOnSlugEnabled, MCPServerTypeOnSlugDisabled)
}

// String returns the wire value.
func (m MCPServerTypeOnSlug) String() string {
	if m == MCPServerTypeOnSlugInherit {
		return mcpServerTypeOnSlugInheritWire
	}
	return string(m)
}

// CodeModeOverride returns the code mode the setting forces on the client's slug, and false when it inherits.
func (m MCPServerTypeOnSlug) CodeModeOverride() (codeMode, overrides bool) {
	return m == MCPServerTypeOnSlugEnabled, m != MCPServerTypeOnSlugInherit
}

// MarshalJSON writes the wire value.
func (m MCPServerTypeOnSlug) MarshalJSON() ([]byte, error) {
	return json.Marshal(m.String())
}

// UnmarshalJSON reads a wire value, refusing an unknown one.
func (m *MCPServerTypeOnSlug) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("invalid server_type_on_slug: %w", err)
	}
	mode, err := ParseMCPServerTypeOnSlug(value)
	if err != nil {
		return err
	}
	*m = mode
	return nil
}

// CodeModeFor reports whether the client runs in code mode on ctx's request: server_type_on_slug on its
// own /mcp/<slug>, is_code_mode_client everywhere else.
func (c *MCPClientConfig) CodeModeFor(ctx context.Context) bool {
	if codeMode, overrides := c.ServerTypeOnSlug.CodeModeOverride(); overrides && ctx != nil {
		if client, _ := ctx.Value(BifrostContextKeyMCPGatewayClient).(string); client == c.Name {
			return codeMode
		}
	}
	return c.IsCodeModeClient
}

// UsesCodeModeGlobalOrSlug reports whether the client runs in code mode on /mcp or on its own slug.
func (c *MCPClientConfig) UsesCodeModeGlobalOrSlug() bool {
	return c.IsCodeModeClient || c.ServerTypeOnSlug == MCPServerTypeOnSlugEnabled
}

// ServesOwnToolsGlobalOrSlug reports whether /mcp or the client's own slug lists its tools directly (not behind code mode).
func (c *MCPClientConfig) ServesOwnToolsGlobalOrSlug() bool {
	return !c.IsCodeModeClient || c.ServerTypeOnSlug == MCPServerTypeOnSlugDisabled
}

// ResolveAllowByDefault settles the flag from the two keys the wire accepts for it: allow_by_default,
// and the earlier allow_on_all_virtual_keys. The current key decides whenever it is present; the
// earlier one is read only in its absence, so a caller that sends both is taken at its current word.
// Neither present is the default, which is off.
//
// Exported because every surface that reads the flag from JSON applies the same rule: the client
// configuration here, and the create and update requests of the HTTP API.
func ResolveAllowByDefault(allowByDefault, allowOnAllVirtualKeys *bool) bool {
	if allowByDefault != nil {
		return *allowByDefault
	}
	if allowOnAllVirtualKeys != nil {
		return *allowOnAllVirtualKeys
	}
	return false
}

// parseToolExecutionTimeoutField parses a tool_execution_timeout JSON value.
// Accepts a Go duration string (e.g. "30s") or a bare integer treated as seconds.
// Rejects negative values and integers that would overflow time.Duration.
func parseToolExecutionTimeoutField(raw json.RawMessage) (time.Duration, error) {
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, fmt.Errorf("invalid tool_execution_timeout: %w", err)
		}
		dur, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("invalid tool_execution_timeout %q: %w", s, err)
		}
		if dur < 0 {
			return 0, fmt.Errorf("invalid tool_execution_timeout: value must be >= 0, got %v", dur)
		}
		return dur, nil
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, fmt.Errorf("invalid tool_execution_timeout: expected a duration string (e.g. \"30s\") or integer seconds: %w", err)
	}
	if n < 0 {
		return 0, fmt.Errorf("invalid tool_execution_timeout: value must be >= 0, got %d", n)
	}
	const maxTimeoutSeconds = math.MaxInt64 / int64(time.Second)
	if n > maxTimeoutSeconds {
		return 0, fmt.Errorf("invalid tool_execution_timeout: value %d seconds overflows duration (max %d)", n, maxTimeoutSeconds)
	}
	return time.Duration(n) * time.Second, nil
}

// MarshalJSON emits tool_execution_timeout as a duration string so it round-trips
// correctly — default time.Duration marshaling emits nanoseconds, but UnmarshalJSON
// treats bare integers as seconds.
//
// It also writes allow_by_default under its earlier name, allow_on_all_virtual_keys, with the same
// value, so a reader that still knows only that key sees the same answer.
func (c MCPClientConfig) MarshalJSON() ([]byte, error) {
	type alias MCPClientConfig
	type shadow struct {
		ToolExecutionTimeout  string `json:"tool_execution_timeout,omitempty"`
		AllowOnAllVirtualKeys bool   `json:"allow_on_all_virtual_keys"`
		*alias
	}
	s := shadow{alias: (*alias)(&c), AllowOnAllVirtualKeys: c.AllowByDefault}
	if c.ToolExecutionTimeout > 0 {
		s.ToolExecutionTimeout = c.ToolExecutionTimeout.String()
	}
	return json.Marshal(s)
}

func parseFlexibleDurationField(v any, fieldName string) (time.Duration, error) {
	switch t := v.(type) {
	case string:
		d, err := time.ParseDuration(strings.TrimSpace(t))
		if err != nil {
			return 0, fmt.Errorf("invalid %s duration %q: %w", fieldName, t, err)
		}
		return d, nil
	case json.Number:
		raw := strings.TrimSpace(t.String())
		if raw == "" {
			return 0, fmt.Errorf("invalid %s: empty numeric value", fieldName)
		}
		if strings.Contains(raw, ".") {
			return 0, fmt.Errorf("invalid %s value %q: fractional numeric values are not allowed; use an integer nanosecond value or a duration string like \"10m\"", fieldName, raw)
		}

		// Keep parity with JavaScript-safe integer range for config interchange.
		const maxSafeJSONInt int64 = 9007199254740991
		const minSafeJSONInt int64 = -9007199254740991

		var ns int64
		if strings.ContainsAny(raw, "eE") {
			rat := new(big.Rat)
			if _, ok := rat.SetString(raw); !ok {
				return 0, fmt.Errorf("invalid %s value %q: expected an integer nanosecond value", fieldName, raw)
			}
			if rat.Denom().Cmp(big.NewInt(1)) != 0 {
				return 0, fmt.Errorf("invalid %s value %q: fractional numeric values are not allowed; use an integer nanosecond value or a duration string like \"10m\"", fieldName, raw)
			}
			if !rat.Num().IsInt64() {
				return 0, fmt.Errorf("invalid %s value %q: out of int64 range for nanoseconds", fieldName, raw)
			}
			ns = rat.Num().Int64()
		} else {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("invalid %s value %q: expected an integer nanosecond value", fieldName, raw)
			}
			ns = parsed
		}

		if ns < minSafeJSONInt || ns > maxSafeJSONInt {
			return 0, fmt.Errorf("invalid %s value %q: exceeds safe integer range", fieldName, raw)
		}
		return time.Duration(ns), nil
	default:
		return 0, fmt.Errorf("invalid %s type %T: expected duration string (e.g. \"10m\") or number", fieldName, v)
	}
}

// NewMCPClientConfigFromMap creates a new MCP client config from a map[string]any.
func NewMCPClientConfigFromMap(configMap map[string]any) *MCPClientConfig {
	var config MCPClientConfig
	data, err := MarshalSorted(configMap)
	if err != nil {
		return nil
	}
	if err := Unmarshal(data, &config); err != nil {
		return nil
	}
	return &config
}

// MCPConnectionType defines the communication protocol for MCP connections
type MCPConnectionType string

const (
	MCPConnectionTypeHTTP      MCPConnectionType = "http"      // HTTP-based connection
	MCPConnectionTypeSTDIO     MCPConnectionType = "stdio"     // STDIO-based connection
	MCPConnectionTypeSSE       MCPConnectionType = "sse"       // Server-Sent Events connection
	MCPConnectionTypeInProcess MCPConnectionType = "inprocess" // In-process (in-memory) connection
	MCPConnectionTypeOpenAPI   MCPConnectionType = "openapi"   // In-process server synthesized from an OpenAPI spec; tools proxy HTTP calls upstream
)

// OTelNetworkTransport returns the OTel semconv network.transport value: stdio→"pipe",
// http/sse/openapi→"tcp" (openapi tools reach their upstream over HTTP). InProcess has
// none, so it returns "" and callers omit the attribute.
func (c MCPConnectionType) OTelNetworkTransport() string {
	switch c {
	case MCPConnectionTypeSTDIO:
		return "pipe"
	case MCPConnectionTypeHTTP, MCPConnectionTypeSSE, MCPConnectionTypeOpenAPI:
		return "tcp"
	default:
		return ""
	}
}

// MCPStdioConfig defines how to launch a STDIO-based MCP server.
type MCPStdioConfig struct {
	Command string   `json:"command"` // Executable command to run
	Args    []string `json:"args"`    // Command line arguments
	Envs    []string `json:"envs"`    // Environment variables required
}

// MCPTLSConfig holds TLS options for HTTP and SSE MCP connections.
// InsecureSkipVerify takes priority over CACertPEM when both are set.
type MCPTLSConfig struct {
	InsecureSkipVerify bool       `json:"insecure_skip_verify,omitempty"` // Disable TLS certificate verification (development only)
	CACertPEM          *SecretVar `json:"ca_cert_pem,omitempty"`          // PEM-encoded CA certificate to trust (supports env.*)
}

// MCPOpenAPICredential is the secret material for one securitySchemes entry of an
// OpenAPI-backed MCP client. apiKey and http-bearer schemes use Value; http-basic
// uses Username and Password.
type MCPOpenAPICredential struct {
	Value    *SecretVar `json:"value,omitempty"`    // apiKey value or bearer token
	Username *SecretVar `json:"username,omitempty"` // http basic user
	Password *SecretVar `json:"password,omitempty"` // http basic password
}

// MCPOpenAPIConfig configures an MCP client whose server is synthesized from an
// OpenAPI/Swagger document (ConnectionType == MCPConnectionTypeOpenAPI).
//
// At least one of Spec, SpecFile or SpecURL supplies the document, in that order of
// precedence. Spec is the inline text (JSON or YAML) and is what the API stores;
// SpecFile is a config.json-only path resolved relative to the config directory at
// load time; SpecURL is fetched at every connect when Spec and SpecFile are empty.
// Next to Spec, SpecFile and SpecURL record where it came from, and SpecURL still
// resolves relative servers.
//
// The Spec*, OpenAPIVersion and OperationCount fields are computed by the server at
// write time from the parsed document and are informational on read.
type MCPOpenAPIConfig struct {
	Spec                string                          `json:"spec,omitempty"`                 // Inline spec text (JSON or YAML); omitted from API reads
	SpecURL             *string                         `json:"spec_url,omitempty"`             // Fetch source when Spec is empty, else provenance
	SpecFile            *string                         `json:"spec_file,omitempty"`            // config.json only: path resolved into Spec at load
	BaseURL             *string                         `json:"base_url,omitempty"`             // Upstream base URL; defaults to the spec's first server
	SecurityCredentials map[string]MCPOpenAPICredential `json:"security_credentials,omitempty"` // Keyed by securitySchemes name
	IncludeDeprecated   bool                            `json:"include_deprecated,omitempty"`   // Expose operations marked deprecated
	MaxResponseBytes    int                             `json:"max_response_bytes,omitempty"`   // Upstream body cap returned to the model (0 = default)
	SpecSize            int                             `json:"spec_size,omitempty"`            // Server-computed: spec byte length
	SpecHash            string                          `json:"spec_hash,omitempty"`            // Server-computed: sha256 hex of Spec
	SpecTitle           string                          `json:"spec_title,omitempty"`           // Server-computed: info.title
	OpenAPIVersion      string                          `json:"openapi_version,omitempty"`      // Server-computed: detected spec version
	OperationCount      int                             `json:"operation_count,omitempty"`      // Server-computed: synthesized tool count
}

// HasSpecSource reports whether any of Spec, SpecFile or SpecURL is set.
func (c *MCPOpenAPIConfig) HasSpecSource() bool {
	if c == nil {
		return false
	}
	if strings.TrimSpace(c.Spec) != "" {
		return true
	}
	if c.SpecFile != nil && strings.TrimSpace(*c.SpecFile) != "" {
		return true
	}
	return c.SpecURL != nil && strings.TrimSpace(*c.SpecURL) != ""
}

// MarshalForStorage serializes MCPTLSConfig for DB persistence.
// ca_cert_pem is stored as a plain string ("env.VAR_NAME" or literal PEM).
// For HTTP API responses use json.Marshal so clients receive the full SecretVar object.
func (t *MCPTLSConfig) MarshalForStorage() ([]byte, error) {
	if t == nil {
		return []byte("null"), nil
	}
	type tlsConfigStorage struct {
		InsecureSkipVerify bool   `json:"insecure_skip_verify,omitempty"`
		CACertPEM          string `json:"ca_cert_pem,omitempty"`
	}
	a := tlsConfigStorage{InsecureSkipVerify: t.InsecureSkipVerify}
	if t.CACertPEM != nil {
		a.CACertPEM = SecretVarAsString(t.CACertPEM)
	}
	return json.Marshal(a)
}

type MCPConnectionState string

const (
	// MCPConnectionStateHealthy means Bifrost's own periodic connection check
	// (heartbeat/list_tools for sticky clients, list_tools for per-call ones)
	// most recently succeeded. Replaces the old "connected" state — renamed
	// because that name implied exactly one shared TCP connection, which
	// doesn't fit per-call auth types cleanly.
	MCPConnectionStateHealthy MCPConnectionState = "healthy"
	// MCPConnectionStateUnstable means Bifrost's own periodic connection check
	// most recently failed with a transient-classified error. Purely
	// informational — unlike MCPConnectionStateNeedsReauth, this never gates
	// execution; tool calls are still attempted normally. Reflects only
	// Bifrost's own connection checks to the server, never the outcome of
	// real tool calls made through it, in either direction. Self-heals to
	// Healthy on the next successful check, no human action implied. Replaces
	// the old "disconnected" state.
	MCPConnectionStateUnstable MCPConnectionState = "unstable"
	// MCPConnectionStateError is a data-consistency fallback used only by the
	// HTTP client-list handler when a client is registered in the config
	// store but missing from the runtime manager entirely — a different,
	// deeper anomaly than anything in the normal connect/health lifecycle
	// below, which never assigns this value.
	MCPConnectionStateError               MCPConnectionState = "error"                // Client is in an error state, and cannot be used
	MCPConnectionStatePendingVerification MCPConnectionState = "pending_verification" // Declared (typically via config.json) but the one-time auth/test flow has not been completed by an admin yet
	MCPConnectionStateDisabled            MCPConnectionState = "disabled"             // Client is intentionally disabled by the user
	// MCPConnectionStateNeedsReauth means this client was previously authorized and
	// connected at least once, but a credential an admin is responsible for can no
	// longer be used and needs a human to repair it. This is distinct from
	// MCPConnectionStatePendingVerification, which means the one-time initial setup was
	// never completed in the first place; NeedsReauth means setup succeeded once and the
	// credential died later. What "the credential" is depends on the auth type:
	//   - Shared-connection auth types: the connection credential itself died; the
	//     upstream OAuth token was rejected/expired with no way to silently recover
	//     (see ErrOAuth2TokenExpired) and the connection cannot be re-established
	//     until an admin reauthorizes. The runtime manager holds this state, and
	//     unlike Unstable, it IS a hard gate: prepareToolExecution refuses tool
	//     calls outright rather than attempting them against a known-dead
	//     credential, and the periodic checker goes quiet on this client until
	//     an explicit reauthorize — no auto-heal.
	//   - Per-user auth types: a response-only projection computed when listing the
	//     registry, never stored in the runtime manager (whose state stays
	//     healthy). It means the retained admin credential used for periodic
	//     tool-list discovery needs repair; end-user credentials and tool calls
	//     keep working, only the tool list stops refreshing until an admin repairs
	//     the discovery credential.
	MCPConnectionStateNeedsReauth MCPConnectionState = "needs_reauth"
	// MCPConnectionStateDegraded is a read-time aggregate value, never a
	// node's own local State: it means multiple instances of a distributed
	// deployment each hold a different self-reported state for the same
	// client (e.g. one instance's periodic check currently sees Healthy
	// while another's currently sees Unstable). Only meaningful for states
	// that can genuinely vary per instance in the first place (Healthy,
	// Unstable, PendingVerification); NeedsReauth/Disabled are config-
	// sourced facts expected to already agree everywhere, so disagreement
	// on those is a propagation problem, not something this value covers.
	// A single-instance deployment never produces this value.
	MCPConnectionStateDegraded MCPConnectionState = "degraded"
)

// MCPConnectionFailureStage names the step of Bifrost's own connection
// handling that most recently failed for a client. It is the "what was
// Bifrost doing when this broke" half of an MCPConnectionFailure; the error
// text is the other half.
type MCPConnectionFailureStage string

const (
	// MCPConnectionFailureStageConnect is establishing the shared connection:
	// the dial, the MCP initialize handshake, the connect plugin gate, or the
	// initial list_tools a fresh connection must pass before it counts as
	// established.
	MCPConnectionFailureStageConnect MCPConnectionFailureStage = "connect"
	// MCPConnectionFailureStagePing is the periodic check's ping over an
	// existing shared connection.
	MCPConnectionFailureStagePing MCPConnectionFailureStage = "ping"
	// MCPConnectionFailureStageListTools is the periodic check's list_tools
	// over an existing shared connection.
	MCPConnectionFailureStageListTools MCPConnectionFailureStage = "list_tools"
	// MCPConnectionFailureStageToolDiscovery is the periodic check's
	// ephemeral connect-discover-close cycle for per-call auth types, which
	// never hold a shared connection to ping.
	MCPConnectionFailureStageToolDiscovery MCPConnectionFailureStage = "tool_discovery"
	// MCPConnectionFailureStageTransportLost is a live SSE connection
	// dropping underneath the client, outside any check.
	MCPConnectionFailureStageTransportLost MCPConnectionFailureStage = "transport_lost"
	// MCPConnectionFailureStageCredential is a credential the client depends
	// on becoming unusable: an OAuth refresh rejected upstream, a rotation
	// that invalidated the stored token, or a retained admin discovery
	// credential that needs repair.
	MCPConnectionFailureStageCredential MCPConnectionFailureStage = "credential"
)

// MCPConnectionFailure records why a client most recently left, or failed to
// reach, MCPConnectionStateHealthy on this instance. It is the explanation
// behind a non-healthy State: which step failed, the error it failed with,
// when that last happened, and when the current run of failures began.
//
// Lifecycle: written by every failure path that moves State away from
// Healthy (the periodic connection check, a failed connect attempt, a dropped
// SSE transport, a dead credential), refreshed on every subsequent failure so
// At always reflects the most recent attempt while Since keeps the first, and
// cleared the moment any success moves State back to Healthy. It is only ever
// replaced wholesale, never mutated in place, so a snapshot that copied the
// pointer keeps describing the failure it was taken with.
type MCPConnectionFailure struct {
	Stage   MCPConnectionFailureStage `json:"stage"`   // Which step of Bifrost's own connection handling failed
	Message string                    `json:"message"` // The error, whitespace-collapsed and length-bounded
	At      time.Time                 `json:"at"`      // The most recent failed attempt
	Since   time.Time                 `json:"since"`   // The first failed attempt of the current unhealthy run
}

// MCPInstanceState is one instance's own view of a client: its self-reported
// connection state and, when that state is not Healthy, the failure behind
// it. A single instance's view is just this pair; a distributed deployment
// compares one per instance to decide whether they agree.
type MCPInstanceState struct {
	State       MCPConnectionState    `json:"state"`
	LastFailure *MCPConnectionFailure `json:"last_failure,omitempty"`
}

// MCPClientState represents a connected MCP client: its configuration and
// connection state. It is used internally by the MCP manager to track the
// state of a connected MCP client. It carries no discovery data — a client's
// discovered tools, instructions, resources and prompts live in the manager's
// MCPDiscoveryStore, fetched separately by whoever needs them.
type MCPClientState struct {
	Name              string                   // Unique name for this client
	Conn              *client.Client           // Active MCP client connection
	ExecutionConfig   *MCPClientConfig         // Tool filtering settings
	ConnectionInfo    *MCPClientConnectionInfo `json:"connection_info"` // Connection metadata for management
	CancelFunc        context.CancelFunc       `json:"-"`               // Cancel function for SSE connections (not serialized)
	State             MCPConnectionState       // Connection state (healthy, unstable, needs_reauth, ...)
	LastFailure       *MCPConnectionFailure    `json:"last_failure,omitempty"` // Why State is not Healthy; nil while Healthy (see MCPConnectionFailure)
	ConnGeneration    uint64                   `json:"-"`                      // Counts connection and per-call credential swaps; late writers compare against it to detect staleness (not serialized)
	LastDiscoveryHash string                   `json:"-"`                      // Content hash of the last discovery (tools, instructions, resources, prompts) the change callback fired for; gates it to genuine changes (not serialized)
}

// MCPClientConnectionInfo stores metadata about how a client is connected.
type MCPClientConnectionInfo struct {
	Type               MCPConnectionType `json:"type"`                           // Connection type (HTTP, STDIO, SSE, or InProcess)
	ConnectionURL      *string           `json:"connection_url,omitempty"`       // HTTP/SSE endpoint URL (for HTTP/SSE connections)
	StdioCommandString *string           `json:"stdio_command_string,omitempty"` // Command string for display (for STDIO connections)
}

// MCPClient represents a connected MCP client with its configuration and tools,
// and connection information, after it has been initialized.
// It is returned by GetMCPClients() method in bifrost.
type MCPClient struct {
	Config      *MCPClientConfig      `json:"config"`                 // Tool filtering settings
	Tools       []MCPClientTool       `json:"tools"`                  // Available tools
	State       MCPConnectionState    `json:"state"`                  // Connection state
	LastFailure *MCPConnectionFailure `json:"last_failure,omitempty"` // Why State is not Healthy; nil while Healthy

	Resources         []mcp.Resource         `json:"resources,omitempty"`
	ResourceTemplates []mcp.ResourceTemplate `json:"resource_templates,omitempty"`
	Prompts           []mcp.Prompt           `json:"prompts,omitempty"`
}

// SetMCPResult keeps the MCP server's own result beside content, the message content Bifrost made from
// it, so the /mcp gateway can pass the result through unchanged.
func (m *ChatToolMessage) SetMCPResult(result *mcp.CallToolResult, content *ChatMessageContent) {
	m.mcpResult = result
	if content != nil && len(content.ContentBlocks) == 0 && content.ContentStr != nil {
		m.mcpResultText, m.mcpResultIsText = *content.ContentStr, true
		return
	}
	m.mcpResultContent = toolContentFields(content)
}

// MCPResult returns the MCP server's own result while content still matches what Bifrost made from it,
// so a plugin's rewrite (a redaction, say) never leaks the original.
func (m *ChatToolMessage) MCPResult(content *ChatMessageContent) *mcp.CallToolResult {
	if m == nil || m.mcpResult == nil {
		return nil
	}
	if m.mcpResultIsText {
		if content == nil || len(content.ContentBlocks) != 0 || content.ContentStr == nil || *content.ContentStr != m.mcpResultText {
			return nil
		}
		return m.mcpResult
	}
	if !slices.Equal(toolContentFields(content), m.mcpResultContent) {
		return nil
	}
	return m.mcpResult
}

// toolContentFields lists the strings content carries. Copying and comparing unchanged strings copies
// no data, so this stays cheap for media.
func toolContentFields(content *ChatMessageContent) []string {
	if content == nil {
		return nil
	}
	// Presence is recorded apart from the value, so an unset field and a set one never compare equal.
	value := func(s *string) string {
		if s == nil {
			return "0"
		}
		return "1" + *s
	}
	fields := make([]string, 0, 1+5*len(content.ContentBlocks))
	fields = append(fields, value(content.ContentStr))
	for _, block := range content.ContentBlocks {
		fields = append(fields, string(block.Type), value(block.Text))
		switch {
		case block.ImageURLStruct != nil:
			fields = append(fields, block.ImageURLStruct.URL)
		case block.InputAudio != nil:
			fields = append(fields, block.InputAudio.Data, value(block.InputAudio.Format))
		case block.File != nil:
			fields = append(fields, value(block.File.FileData), value(block.File.FileURL), value(block.File.Filename), value(block.File.FileType))
		}
	}
	return fields
}

// MCPClientTool is a tool as an MCP client lists it: its function definition plus what the MCP
// server declared about it.
type MCPClientTool struct {
	ChatToolFunction
	Title        string              `json:"title,omitempty"`
	Icons        []mcp.Icon          `json:"icons,omitempty"`
	OutputSchema json.RawMessage     `json:"output_schema,omitempty"`
	Annotations  *MCPToolAnnotations `json:"annotations,omitempty"`
}

// MCPToolMetadata is what an MCP tool declares besides its function definition and annotations.
// Bifrost-internal: never sent to providers.
type MCPToolMetadata struct {
	Title               string                   `json:"title,omitempty"`
	Icons               []mcp.Icon               `json:"icons,omitempty"`
	OutputSchema        json.RawMessage          `json:"output_schema,omitempty"`
	Meta                json.RawMessage          `json:"meta,omitempty"`                  // the tool's _meta, as sent
	UIResourceURI       string                   `json:"ui_resource_uri,omitempty"`       // MCP Apps: ui:// resource rendering the tool
	Visibility          []string                 `json:"visibility,omitempty"`            // MCP Apps: empty means model and app
	HasParamHeaders     *bool                    `json:"has_param_headers,omitempty"`     // true when validated x-mcp-header bindings exist; false when discovery checked and found none; nil when unchecked (legacy record)
	ParamHeaderBindings []mcp.ParamHeaderBinding `json:"param_header_bindings,omitempty"` // Validated x-mcp-header bindings extracted once at discovery
}

// MCP Apps (SEP-1865) extension id, resource mime type and _meta.ui.visibility values.
const (
	MCPAppsExtension = "io.modelcontextprotocol/ui"
	// MCPOAuthClientCredentialsExtension is the MCP OAuth Client Credentials
	// extension, declared by clients that authenticate with that grant.
	MCPOAuthClientCredentialsExtension = "io.modelcontextprotocol/oauth-client-credentials"
	MCPAppsMimeType                    = "text/html;profile=mcp-app"
	MCPToolVisibilityModel             = "model"
	MCPToolVisibilityApp               = "app"
)

// ModelVisible reports whether a model may see and call the tool; no visibility means yes.
func (m *MCPToolMetadata) ModelVisible() bool {
	return m == nil || len(m.Visibility) == 0 || slices.Contains(m.Visibility, MCPToolVisibilityModel)
}

// AppVisible reports whether an MCP App may call the tool.
func (m *MCPToolMetadata) AppVisible() bool {
	return m == nil || len(m.Visibility) == 0 || slices.Contains(m.Visibility, MCPToolVisibilityApp)
}

// Clone returns an independent deep copy of m, or nil when m is nil.
func (m *MCPToolMetadata) Clone() *MCPToolMetadata {
	if m == nil {
		return nil
	}
	var hasParamHeaders *bool
	if m.HasParamHeaders != nil {
		v := *m.HasParamHeaders
		hasParamHeaders = &v
	}
	var bindings []mcp.ParamHeaderBinding
	if len(m.ParamHeaderBindings) > 0 {
		bindings = make([]mcp.ParamHeaderBinding, len(m.ParamHeaderBindings))
		for i, b := range m.ParamHeaderBindings {
			bindings[i] = mcp.ParamHeaderBinding{
				Path:   slices.Clone(b.Path),
				Header: b.Header,
			}
		}
	}
	return &MCPToolMetadata{
		Title:               m.Title,
		Icons:               slices.Clone(m.Icons),
		OutputSchema:        slices.Clone(m.OutputSchema),
		Meta:                slices.Clone(m.Meta),
		UIResourceURI:       m.UIResourceURI,
		Visibility:          slices.Clone(m.Visibility),
		HasParamHeaders:     hasParamHeaders,
		ParamHeaderBindings: bindings,
	}
}

// MCPToolDetails is a discovered tool's annotations and metadata, persisted beside the tool because
// ChatTool's JSON leaves both out.
type MCPToolDetails struct {
	Annotations *MCPToolAnnotations `json:"annotations,omitempty"`
	Metadata    *MCPToolMetadata    `json:"metadata,omitempty"`
}

// ToolDetails returns, by name, the annotations and metadata of the tools that carry any.
func ToolDetails(tools map[string]ChatTool) map[string]MCPToolDetails {
	var details map[string]MCPToolDetails
	for name, tool := range tools {
		if tool.Annotations == nil && tool.MCP == nil {
			continue
		}
		if details == nil {
			details = make(map[string]MCPToolDetails)
		}
		details[name] = MCPToolDetails{Annotations: tool.Annotations, Metadata: tool.MCP}
	}
	return details
}

// ApplyToolDetails sets the annotations and metadata of each named tool in tools.
func ApplyToolDetails(tools map[string]ChatTool, details map[string]MCPToolDetails) {
	for name, detail := range details {
		if tool, ok := tools[name]; ok {
			meta := detail.Metadata
			if meta != nil && (meta.HasParamHeaders == nil || (*meta.HasParamHeaders && len(meta.ParamHeaderBindings) == 0)) {
				metaCopy := *meta
				bindings := ExtractChatToolParamHeaderBindings(&tool)
				metaCopy.HasParamHeaders = Ptr(len(bindings) > 0)
				metaCopy.ParamHeaderBindings = bindings
				meta = &metaCopy
			}
			tool.Annotations, tool.MCP = detail.Annotations, meta
			tools[name] = tool
		}
	}
}

// ToolHasMCPHeader reports whether tool's input schema declares a non-empty
// x-mcp-header annotation without copying maps or marshaling JSON.
func ToolHasMCPHeader(tool *ChatTool) bool {
	if tool == nil || tool.Function == nil || tool.Function.Parameters == nil {
		return false
	}
	return OrderedMapHasMCPHeader(tool.Function.Parameters.Properties)
}

// MapHasMCPHeader reports whether props or any nested schema object inside it
// declares a non-empty x-mcp-header binding without copying maps or marshaling JSON.
func MapHasMCPHeader(props map[string]any) bool {
	for _, prop := range props {
		if valueHasMCPHeader(prop) {
			return true
		}
	}
	return false
}

// OrderedMapHasMCPHeader reports whether om or any nested schema object inside it
// declares a non-empty x-mcp-header binding without copying maps or marshaling JSON.
func OrderedMapHasMCPHeader(om *OrderedMap) bool {
	if om == nil || om.Len() == 0 {
		return false
	}
	found := false
	om.Range(func(k string, v interface{}) bool {
		if k == "x-mcp-header" {
			if headerName, ok := v.(string); ok && strings.TrimSpace(headerName) != "" {
				found = true
				return false
			}
		}
		if valueHasMCPHeader(v) {
			found = true
			return false
		}
		return true
	})
	return found
}

// ExtractMCPParamHeaderBindings extracts and validates SEP-2243 x-mcp-header bindings
// from mcpTool's input schema. Returns nil when no valid bindings are declared.
func ExtractMCPParamHeaderBindings(mcpTool *mcp.Tool) []mcp.ParamHeaderBinding {
	if mcpTool == nil || !MapHasMCPHeader(mcpTool.InputSchema.Properties) {
		return nil
	}
	return extractValidatedParamHeaderBindings(mcpTool.Name, mcpTool.InputSchema.Type, mcpTool.InputSchema.Properties)
}

// ExtractChatToolParamHeaderBindings extracts and validates SEP-2243 x-mcp-header bindings
// from tool's input schema. Returns nil when no valid bindings are declared.
func ExtractChatToolParamHeaderBindings(tool *ChatTool) []mcp.ParamHeaderBinding {
	if !ToolHasMCPHeader(tool) {
		return nil
	}
	name := ""
	if tool.Function != nil {
		name = tool.Function.Name
	}
	return extractValidatedParamHeaderBindings(name, tool.Function.Parameters.Type, tool.Function.Parameters.Properties.ToMap())
}

func extractValidatedParamHeaderBindings(toolName, schemaType string, rawProps map[string]any) []mcp.ParamHeaderBinding {
	props := sanitizeParamHeaderProperties(rawProps)
	if len(props) == 0 {
		return nil
	}
	tmpTool := &mcp.Tool{
		Name: toolName,
		InputSchema: mcp.ToolInputSchema{
			Type:       schemaType,
			Properties: props,
		},
	}
	if err := mcp.ValidateParamHeaderAnnotations(tmpTool); err != nil {
		return nil
	}
	bindings := mcp.ExtractParamHeaderBindings(tmpTool)
	if len(bindings) == 0 {
		return nil
	}
	slices.SortFunc(bindings, func(a, b mcp.ParamHeaderBinding) int {
		if c := cmp.Compare(strings.ToLower(a.Header), strings.ToLower(b.Header)); c != 0 {
			return c
		}
		return slices.Compare(a.Path, b.Path)
	})
	return bindings
}

func sanitizeParamHeaderProperties(props map[string]any) map[string]any {
	sanitized := make(map[string]any, len(props))
	for key, val := range props {
		if clean, keep := sanitizeParamHeaderSchema(val); keep {
			sanitized[key] = clean
		}
	}
	return sanitized
}

func sanitizeParamHeaderSchema(schema any) (any, bool) {
	switch typed := schema.(type) {
	case bool:
		return nil, false
	case *OrderedMap:
		if typed == nil {
			return nil, false
		}
		return sanitizeParamHeaderSchemaMap(typed.ToMap()), true
	case OrderedMap:
		return sanitizeParamHeaderSchemaMap(typed.ToMap()), true
	case map[string]any:
		return sanitizeParamHeaderSchemaMap(typed), true
	default:
		return schema, true
	}
}

func sanitizeParamHeaderSchemaMap(schema map[string]any) map[string]any {
	copyMap := make(map[string]any, len(schema))
	for key, val := range schema {
		if key == "properties" {
			switch props := val.(type) {
			case map[string]any:
				copyMap[key] = sanitizeParamHeaderProperties(props)
			case *OrderedMap:
				if props != nil {
					copyMap[key] = sanitizeParamHeaderProperties(props.ToMap())
				}
			case OrderedMap:
				copyMap[key] = sanitizeParamHeaderProperties(props.ToMap())
			default:
				copyMap[key] = val
			}
			continue
		}
		copyMap[key] = val
	}
	return copyMap
}

func valueHasMCPHeader(v any) bool {
	switch typed := v.(type) {
	case map[string]any:
		if headerName, ok := typed["x-mcp-header"].(string); ok && strings.TrimSpace(headerName) != "" {
			return true
		}
		for _, nested := range typed {
			if valueHasMCPHeader(nested) {
				return true
			}
		}
	case *OrderedMap:
		return OrderedMapHasMCPHeader(typed)
	case OrderedMap:
		return OrderedMapHasMCPHeader(&typed)
	case []any:
		for _, item := range typed {
			if valueHasMCPHeader(item) {
				return true
			}
		}
	case []OrderedMap:
		for i := range typed {
			if OrderedMapHasMCPHeader(&typed[i]) {
				return true
			}
		}
	case []map[string]any:
		for _, item := range typed {
			if valueHasMCPHeader(item) {
				return true
			}
		}
	}
	return false
}
