// Types for the per-user relay credentials routes (/api/relay-sessions): each user's or virtual
// key's own sign-in or header values for a per_user_oauth or per_user_headers relay.
import { UserSummary, VirtualKeySummary } from "./mcpSessions";

// RelaySessionKind is a row of the list: an OAuth token, a header credential, or a pending sign-in or submission.
export type RelaySessionKind = "token" | "header" | "flow";

// RelaySessionAuthMode is who a row belongs to: a signed-in user or a virtual key.
export type RelaySessionAuthMode = "user" | "vk";

// RelaySessionStatus is a row's state; pending marks a sign-in or submission not finished yet.
export type RelaySessionStatus = "active" | "pending" | "needs_reauth" | "needs_update" | "orphaned";

// RelaySummary names the relay a row is held for.
export interface RelaySummary {
	name: string;
}

export interface RelaySessionRow {
	id: string;
	kind: RelaySessionKind;
	auth_kind: "oauth" | "headers";
	auth_mode: RelaySessionAuthMode;
	relay: RelaySummary;
	user_id?: string | null;
	user?: UserSummary | null;
	virtual_key?: VirtualKeySummary | null;
	status: RelaySessionStatus;
	expires_at?: string | null;
	created_at: string;
	last_refreshed_at?: string | null;
	updated_at?: string | null;
	scopes?: string[];
	has_refresh_token?: boolean;
	// The row is the calling user's own.
	owned_by_caller: boolean;
}

export interface RelaySessionsListResponse {
	sessions: RelaySessionRow[];
	count: number;
	total_count: number;
	limit: number;
	offset: number;
}

export interface RelaySessionsQueryParams {
	q?: string;
	relay_name?: string[];
	kind?: RelaySessionKind[];
	status?: RelaySessionStatus[];
	auth_mode?: RelaySessionAuthMode[];
	user_id?: string[];
	limit?: number;
	offset?: number;
}

export interface RelaySessionConnectRequest {
	relay_name: string;
	// Where the OAuth callback returns to, with status and error appended: a /workspace/ path, or an allowlisted URL.
	return_url?: string;
}

// The answer to connect: the provider's authorize URL to open, or the header submission flow to fill in.
export type RelaySessionConnectResponse =
	| { kind: "oauth"; flow_id: string; authorize_url: string }
	| { kind: "headers"; flow_id: string; required_header_keys: string[]; missing_header_keys: string[] };

export interface RelayOAuthFlowDetail {
	id: string;
	flow_mode: RelaySessionAuthMode;
	status: "pending" | "authorized" | "failed" | "expired";
	relay: RelaySummary;
	user_id?: string | null;
	user?: UserSummary | null;
	virtual_key?: VirtualKeySummary | null;
	expires_at: string;
	created_at: string;
	has_active_token: boolean;
}

export interface RelayHeadersFlowDetail {
	id: string;
	flow_mode: RelaySessionAuthMode;
	status: "pending" | "completed" | "expired";
	relay: RelaySummary;
	user_id?: string | null;
	user?: UserSummary | null;
	virtual_key?: VirtualKeySummary | null;
	expires_at: string;
	created_at: string;
	required_header_keys: string[];
	// Names of the keys the caller's credential already holds, never values.
	submitted_keys?: string[];
	has_active_credential: boolean;
}

export interface RelayHeadersSubmitResponse {
	status: "success";
	credential_id: string;
	updated_at: string;
}