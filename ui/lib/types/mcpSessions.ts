// Types for the MCP Auth Sessions tab + auth landing flow.
// Mirrors the wire shapes in transports/bifrost-http/handlers/mcp_sessions.go.

export type AuthMode = "user" | "vk" | "session";

export type MCPSessionKind = "token" | "flow" | "header";

// Status values vary by Kind:
//   token:  "active" | "orphaned" | "needs_reauth"
//     - "active":       usable credential
//     - "orphaned":     access revoked (no granting VK), credential still intact;
//                       reactivates automatically if access is regained
//     - "needs_reauth": refresh token rejected upstream; user must re-authenticate
//   flow:   "pending"
//     - "pending":      fresh auth in progress; user must complete OAuth.
//                       The list endpoint only returns pending flow rows;
//                       "authorized" / "failed" / "expired" are filtered out
//                       server-side and never reach the wire here.
//   header: "active" | "orphaned" | "needs_update"
//     - "active":       caller-submitted headers, usable
//     - "orphaned":     parallel of OAuth orphaned (lost MCP access via VK
//                       reassignment); reactivates if access is restored
//     - "needs_update": admin changed the PerUserHeaderKeys schema; caller
//                       must resubmit their values
export type MCPSessionStatus = "active" | "orphaned" | "pending" | "needs_reauth" | "needs_update";

export interface MCPClientSummary {
	client_id: string;
	name: string;
	// per_user_discovery: session rows only. Each caller keeps their own
	// discovery on this server; absent when the server keeps one shared one.
	per_user_discovery?: boolean;
}

// MCPSessionDiscovery is what Bifrost discovered with a credential row's
// binding on a server with per_user_discovery on.
export interface MCPSessionDiscovery {
	discovered_at: string;
	tool_count: number;
	prompt_count: number;
	// resource_count counts resources and resource templates together.
	resource_count: number;
}

// RelaySummary names the relay a credential or flow row is held for, in place of mcp_client.
export interface RelaySummary {
	name: string;
}

export interface VirtualKeySummary {
	id: string;
	name: string;
}

// UserSummary: preloaded on user-keyed session and flow rows by the
// enterprise backend (joins against the SCIM users table). OSS leaves it
// absent — the UI falls back to rendering the raw user_id.
export interface UserSummary {
	id: string;
	name?: string;
	email?: string;
}

export interface MCPSessionRow {
	id: string;
	kind: MCPSessionKind;
	// auth_kind disambiguates OAuth vs Headers within "flow" rows so the UI
	// routes Complete-authentication to the correct landing-page kind. For
	// "token" rows it's always "oauth"; for "header" rows always "headers".
	auth_kind: "oauth" | "headers";
	auth_mode: AuthMode;
	user_id?: string | null;
	user?: UserSummary | null;
	virtual_key?: VirtualKeySummary | null;
	mcp_client?: MCPClientSummary | null;
	relay?: RelaySummary | null;
	session_id?: string | null;
	status: MCPSessionStatus;
	expires_at?: string | null;
	created_at: string;
	last_refreshed_at?: string | null;
	// updated_at: header credential rows only — timestamp of the caller's
	// last submission/edit. OAuth rows omit this field.
	updated_at?: string | null;
	oauth_config_id?: string;
	// scopes: token rows only. What the provider reported when it issued the
	// token; absent when the provider omitted scopes from its token response,
	// which many do when granted equals requested.
	scopes?: string[];
	// has_refresh_token: token rows only. Whether the provider issued a
	// refresh token; without one the access token cannot be renewed at use
	// time and the row needs re-auth once it expires.
	has_refresh_token?: boolean;
	// can_reauth mirrors the server-side identity gate on POST /reauth. For
	// user-bound rows it's true only when the calling user matches the row's
	// bound user; for vk/session rows it's always true. The UI hides the
	// Re-authenticate / Edit values action when false. Always false for
	// kind === "flow" rows — those are completed via /api/oauth/per-user/
	// flows/{id}/start, not /reauth, and the UI's flow branch ignores this field.
	can_reauth: boolean;
	// can_refresh mirrors what POST /refresh accepts for this row: an active token or header
	// credential of a user or virtual-key caller on a server with per_user_discovery on, refreshable
	// by the same callers as can_reauth. The UI offers Refresh tools only when true.
	can_refresh?: boolean;
	// owned_by_caller: the row is bound to the calling user's own identity (user mode, their user
	// ID), which they manage end to end.
	owned_by_caller?: boolean;
	// discovery: token and header rows of user and virtual-key callers on a
	// server with per_user_discovery on, when the binding holds one.
	discovery?: MCPSessionDiscovery | null;
}

export interface MCPSessionsListResponse {
	sessions: MCPSessionRow[];
	// Pagination envelope mirrors the backend in handlers/mcp_sessions.go.
	// Optional on this interface so older deployments (or future callers
	// that ignore paging) still type-check.
	count?: number;
	total_count?: number;
	limit?: number;
	offset?: number;
}

// MCPSessionsQueryParams maps to the query string accepted by
// GET /api/mcp/sessions. Array fields are csv-encoded by the API layer.
// Empty/omitted values are not sent on the wire — the backend treats
// missing as "no filter" for that field.
export interface MCPSessionsQueryParams {
	q?: string;
	// Exact-match filter pinning the list to a single identity (user_id,
	// virtual key id, or session id). Distinct from the fuzzy `q` search.
	identity?: string;
	kind?: MCPSessionKind[];
	status?: MCPSessionStatus[];
	auth_mode?: AuthMode[];
	mcp_client_id?: string[];
	virtual_key_id?: string[];
	// Multi-select user filter (enterprise only — see the Users sidebar
	// section). Distinct from `identity` above: this is a facet, not a
	// single deep-link pin.
	user_id?: string[];
	limit?: number;
	offset?: number;
}

export interface MCPSessionReauthResponse {
	// authorize_url is the URL the caller should redirect to. For OAuth rows
	// it's the upstream authorize endpoint; for header credential rows it's
	// the bifrost auth-landing page that serves the submission form.
	authorize_url: string;
	// submit_url is set on header re-auth and matches authorize_url; kept
	// for callers that want to be explicit about the underlying surface.
	submit_url?: string;
	session_id: string;
	kind?: "oauth" | "headers";
}

// MCPSessionRefreshResponse is what POST /refresh found with the row's stored credential.
export interface MCPSessionRefreshResponse {
	status: string;
	tool_count: number;
	prompt_count: number;
	resource_count: number; // resources plus resource templates
}

export interface MCPFlowDetail {
	id: string;
	flow_mode: AuthMode;
	status: "pending" | "authorized" | "failed" | "expired";
	mcp_client?: MCPClientSummary | null;
	relay?: RelaySummary | null;
	oauth_config_id: string;
	user_id?: string | null;
	user?: UserSummary | null;
	virtual_key?: VirtualKeySummary | null;
	session_id?: string | null;
	expires_at: string;
	created_at: string;
	// True when an active token already exists for this binding. Combined with
	// status='pending' it means OAuth was re-initiated unnecessarily — the
	// auth page should treat it as already authenticated.
	has_active_token?: boolean;
}

export interface MCPFlowStartResponse {
	authorize_url: string;
}

/** @deprecated Send the dashboard page as a `return_url` path instead. */
export type MCPSessionConnectOrigin = "home";

// Names exactly one of mcp_client_id and relay_name: the MCP client, or the per-user relay, to connect.
export interface MCPSessionConnectRequest {
	mcp_client_id?: string;
	relay_name?: string;
	/** @deprecated Use `return_url`. */
	origin?: MCPSessionConnectOrigin;
	// Where the OAuth callback returns to, with status and error appended: a /workspace/ path, or an allowlisted URL.
	return_url?: string;
}

// POST /mcp/sessions/connect: an OAuth sign-in answers the provider's authorize URL to open;
// a header submission answers the flow to submit to and the header names it needs.
export type MCPSessionConnectResponse =
	| { kind: "oauth"; flow_id: string; authorize_url: string }
	| { kind: "headers"; flow_id: string; required_header_keys: string[]; missing_header_keys: string[] };