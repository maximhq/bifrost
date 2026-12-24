import { Function as ToolFunction } from "./logs";
import { SecretVar } from "./schemas";

export type MCPConnectionType = "http" | "stdio" | "sse" | "openapi";

// ---------------------------------------------------------------------------
// OpenAPI-backed servers (connection_type === "openapi"): Bifrost synthesizes
// the MCP server from an OpenAPI/Swagger document; every supported operation
// becomes a tool whose call is proxied to the described API.
// ---------------------------------------------------------------------------

// Secret material for one securitySchemes entry. apiKey and http-bearer
// schemes use value; http-basic uses username and password.
export interface MCPOpenAPICredential {
	value?: SecretVar;
	username?: SecretVar;
	password?: SecretVar;
}

export interface MCPOpenAPIConfig {
	// Inline document text (JSON or YAML). Write-only: client reads omit it;
	// GET /mcp/client/{id}/openapi-spec serves it on demand.
	spec?: string;
	// Fetched on create when spec is empty; kept as provenance afterwards.
	spec_url?: string;
	// Upstream base URL. Defaults to the document's first server.
	base_url?: string;
	// Keyed by the document's securitySchemes name. Redacted on GET; sending a
	// redacted value back keeps the stored secret.
	security_credentials?: Record<string, MCPOpenAPICredential>;
	include_deprecated?: boolean;
	// Cap on the upstream response body returned to the model (0 = default).
	max_response_bytes?: number;
	// Server-computed, read-only metadata describing the stored document.
	spec_size?: number;
	spec_hash?: string;
	spec_title?: string;
	openapi_version?: string;
	operation_count?: number;
}

export type MCPOpenAPISecuritySchemeType = "apiKey" | "http" | "oauth2" | "openIdConnect" | "mutualTLS";

export interface MCPOpenAPISecurityScheme {
	name: string;
	type: MCPOpenAPISecuritySchemeType;
	in?: "header" | "query" | "cookie"; // apiKey only
	param_name?: string; // apiKey only
	scheme?: string; // http only: bearer | basic
	description?: string;
	supported: boolean;
	reason?: string; // why unsupported
}

export interface MCPOpenAPIPreviewTool {
	name: string;
	operation_id?: string;
	method: string;
	path: string;
	summary?: string;
	description?: string;
	deprecated?: boolean;
	input_schema?: Record<string, unknown>;
	annotations?: Record<string, unknown>;
	warnings?: string[];
}

export interface MCPOpenAPIUnsupportedOperation {
	operation_id?: string;
	method: string;
	path: string;
	reason: string;
}

export interface MCPOpenAPIPreviewRequest {
	spec?: string;
	spec_url?: string;
	base_url?: string;
	include_deprecated?: boolean;
	// The name the client will have, so tool names are shortened as create shortens them.
	client_name?: string;
}

export interface MCPOpenAPIPreviewResponse {
	title: string;
	version: string;
	openapi_version: string;
	description?: string;
	servers: string[];
	base_url?: string;
	// No base URL needed: every operation declares its own server.
	operation_servers?: boolean;
	security_schemes: MCPOpenAPISecurityScheme[];
	tools: MCPOpenAPIPreviewTool[];
	unsupported: MCPOpenAPIUnsupportedOperation[];
	warnings: string[];
	tool_count: number;
	spec_size: number;
	spec_hash: string;
	// The fetched document text, present only when the request named a spec_url.
	spec?: string;
	// The URL that text was finally read from after redirects; relative servers resolve against it.
	spec_url?: string;
}

export type MCPConnectionState =
	| "healthy"
	| "unstable"
	| "error"
	| "pending_verification"
	| "disabled"
	| "needs_reauth"
	// Read-time aggregate value, never a single instance's own reported
	// state: multiple instances of a distributed deployment currently
	// report different states for this client. Never produced by a
	// single-instance deployment.
	| "degraded";

export type MCPAuthType =
	| "none"
	| "headers"
	| "oauth"
	| "per_user_oauth"
	| "per_user_headers"
	| "token_exchange"
	| "client_credentials"
	| "aws_sigv4";

// Which step of Bifrost's own connection handling failed. Mirrors the Go
// MCPConnectionFailureStage constants.
export type MCPConnectionFailureStage = "connect" | "ping" | "list_tools" | "tool_discovery" | "transport_lost" | "credential";

// Why a server's state is not healthy: the step that failed, the error it
// failed with, the most recent failed attempt, and when the current run of
// failures began. Absent while healthy.
export interface MCPConnectionFailure {
	stage: MCPConnectionFailureStage;
	message: string;
	at: string;
	since: string;
}

// One instance's own view of a server in a distributed deployment.
export interface MCPInstanceState {
	state: MCPConnectionState;
	last_failure?: MCPConnectionFailure;
}

// Lifecycle states for a per-user MCP header credential row. Mirrors the
// status column on mcp_per_user_header_credentials.
//   - active:       caller-submitted, usable
//   - orphaned:     caller lost access via VK reassignment; auto-reactivates
//                   if access is regained
//   - needs_update: admin changed the PerUserHeaderKeys schema; caller must
//                   resubmit values
export type MCPHeadersUserCredentialStatus = "active" | "orphaned" | "needs_update";

export type { SecretVar };

export interface MCPStdioConfig {
	command: string;
	args: string[];
	envs: string[];
}

export interface MCPTLSConfig {
	insecure_skip_verify?: boolean;
	ca_cert_pem?: SecretVar;
}

// Delegated token-exchange scoping for auth_type === "token_exchange": each
// caller's identity-provider token is exchanged at runtime for a short-lived
// token scoped to this server's audience. Carries no credentials — the
// exchange endpoint and client come from the deployment's identity-provider
// integration.
export interface MCPTokenExchangeConfig {
	audience: string; // Resource identifier at the identity provider, e.g. "api://jira-mcp"
	// Identity-provider application authorized to perform exchanges for this
	// audience — typically a dedicated registration carrying the
	// token-exchange (or on-behalf-of) grant, separate from the SSO login
	// application. Required unless use_idp_credentials is true. Redacted on
	// GET.
	client_id?: SecretVar;
	client_secret?: SecretVar; // Omit for public clients. Ignored when use_idp_credentials is true. Redacted on GET.
	// When true, performs the exchange as the SSO login application itself
	// instead of client_id/client_secret above, which are then ignored. Some
	// providers require this — Microsoft Entra ID's on-behalf-of grant only
	// accepts an assertion audienced to the exchanging application, and the
	// SSO login flow always requests a token self-audienced to itself, so a
	// separate exchange application can never receive a usable one.
	use_idp_credentials?: boolean;
	// Optional scopes on the exchanged token. Include "offline_access" (where
	// the identity provider supports it) so the retained admin discovery
	// credential gets a refresh token and stays self-renewing.
	scopes?: string[];
	// Overrides where the exchange request is sent, for identity providers
	// that bind an audience to a specific authorization server distinct from
	// the one used for SSO login (e.g. Okta's per-resource Custom
	// Authorization Servers). Leave empty to use the deployment's SSO login
	// issuer, which is correct for providers with one tenant-wide token
	// endpoint (Entra, Auth0).
	authorization_server_url?: string;
	// "id_jag" selects Cross App Access: the identity provider issues an ID-JAG
	// for `audience` (the upstream authorization server's issuer), which the
	// upstream authorization server exchanges for its own token.
	profile?: MCPTokenExchangeProfile;
	resource?: string; // id_jag: resource indicator sent to the identity provider; omitted when empty
	resource_token_endpoint?: string; // id_jag: upstream token endpoint; discovered when empty
	resource_client_id?: SecretVar; // id_jag: Bifrost's client at the upstream authorization server. Redacted on GET.
	resource_client_secret?: SecretVar; // id_jag: omit for a public client. Redacted on GET.
	resource_client_auth_method?: MCPResourceClientAuthMethod; // id_jag: how the secret is sent; "" follows discovery
	resource_private_key?: SecretVar; // id_jag: PEM key for private_key_jwt at the upstream, instead of a secret. Redacted on GET.
	resource_key_id?: string; // id_jag: kid header of the client assertion
	resource_signing_algorithm?: string; // id_jag: default RS256
	resource_assertion_audience?: string; // id_jag: client assertion aud; defaults to the upstream token endpoint
	resource_auth_mode?: MCPResourceAuthMode; // form only, never sent: the upstream authentication the admin chose
}

export type MCPTokenExchangeProfile = "" | "id_jag";

export type MCPResourceClientAuthMethod = "" | "client_secret_basic" | "client_secret_post";

export type MCPResourceAuthMode = "secret" | "private_key";

// OAuth client_credentials grant for auth_type === "client_credentials", with
// credentials registered at the upstream's authorization server beforehand.
// token_url, auth_method and signing_algorithm are filled in on save when empty.
export interface MCPClientCredentialsConfig {
	token_url?: string; // discovered on save when empty
	client_id?: SecretVar; // Redacted on GET.
	client_secret?: SecretVar; // or private_key, never both. Redacted on GET.
	auth_method?: MCPResourceClientAuthMethod; // how the secret is sent; "" follows the server
	private_key?: SecretVar; // PEM RSA or EC key signing the client assertion. Redacted on GET.
	key_id?: string; // kid header of the client assertion
	signing_algorithm?: string; // "" chooses from the key on save
	assertion_audience?: string; // client assertion aud; defaults to token_url
	scopes?: string[];
	resource?: string; // resource indicator; omitted = the server URL
	audience?: string; // audience parameter (Auth0); omitted = not sent
	auth_mode?: MCPResourceAuthMode; // form only, never sent
	scopes_text?: string; // form only: comma-separated scopes
	omit_resource?: boolean; // form only: send resource "" so none is sent
}

// SigV4 signing for auth_type === "aws_sigv4": Bifrost signs every request with
// its own AWS identity, optionally assuming role_arn first. Values held in an env
// or vault reference are masked on GET; literals read back as set.
export interface MCPAWSSigV4Config {
	region: SecretVar; // signing region, required
	service?: MCPAWSSigV4Service; // empty: bedrock-agentcore
	role_arn?: SecretVar; // role to assume before signing
	external_id?: SecretVar; // needs role_arn
	session_name?: SecretVar; // needs role_arn; empty: bifrost-session
}

export type MCPAWSSigV4Service = "bedrock-agentcore" | "aws-mcp" | "lambda" | "execute-api";

export interface OAuthConfig {
	client_id: SecretVar;
	client_secret?: SecretVar; // Optional for public clients using PKCE
	authorize_url?: string; // Optional, will be discovered from server_url if not provided
	token_url?: string; // Optional, will be discovered from server_url if not provided
	registration_url?: string; // Optional, for dynamic client registration
	scopes?: string[]; // Optional, can be discovered
	server_url?: string; // MCP server URL for OAuth discovery (automatically set from connection_string)
	resource?: string; // Optional OAuth resource indicator; omitted when empty
	use_client_metadata_document?: boolean; // Register with Bifrost's Client ID Metadata Document; excludes client_id
}

/** OAuth fields allowed on MCP client update. Any field left unset keeps its stored value. */
export interface OAuthConfigUpdate {
	client_id?: SecretVar;
	client_secret?: SecretVar;
	authorize_url?: string;
	token_url?: string;
	registration_url?: string;
	scopes?: string[];
	resource?: string;
}

// Code mode on a client's own /mcp/<slug>; "inherit" follows is_code_mode_client.
export type MCPServerTypeOnSlug = "inherit" | "enabled" | "disabled";

// "inherit" follows the global mcp_last_user_credential setting.
export type MCPLastUserCredential = "inherit" | "enabled" | "disabled";

// Whose sign-in is standing in for an expired admin sign-in.
export interface MCPLastUserCredentialInUse {
	auth_mode: "user" | "vk" | "session";
	user_id?: string;
	user?: { id: string; name?: string };
	virtual_key?: { id: string; name: string };
	signed_in_at?: string; // RFC3339
	used_at: string; // RFC3339, when it last refreshed the tool list
}

export interface MCPClientConfig {
	client_id: string; // Maps to ClientID in TableMCPClient
	name: string;
	description?: string; // One-line summary shown to models in the code mode catalogue (omitted = none)
	endpoint_slug?: string; // URL-safe, immutable after creation; served at /mcp/<slug>
	is_code_mode_client?: boolean;
	server_type_on_slug?: MCPServerTypeOnSlug;
	connection_type: MCPConnectionType;
	connection_string?: SecretVar;
	stdio_config?: MCPStdioConfig;
	tls_config?: MCPTLSConfig;
	// Present for openapi clients; spec omitted and credentials redacted on GET.
	openapi_config?: MCPOpenAPIConfig;
	auth_type?: MCPAuthType;
	oauth_config_id?: string;
	oauth_client_id?: SecretVar; // Redacted existing client ID (populated on GET for oauth clients)
	oauth_client_secret?: SecretVar; // Redacted existing client secret (populated on GET for oauth clients)
	// Remaining oauth_config fields, populated on GET for oauth clients so the
	// full config can be reviewed and edited, not just the credentials.
	oauth_authorize_url?: string;
	oauth_token_url?: string;
	oauth_registration_url?: string;
	oauth_scopes?: string[];
	oauth_resource?: string;
	tools_to_execute?: string[];
	tools_to_auto_execute?: string[];
	prompts_to_expose?: string[] | null; // Prompts served through the gateway; null/absent = all, [] = none
	resources_to_expose?: string[] | null; // Resource URIs and URI templates served; null/absent = all, [] = none
	headers?: Record<string, SecretVar>;
	// per_user_header_keys: admin-declared header *names* that each caller
	// must supply when auth_type === "per_user_headers". Values live per-user
	// in the credential store, not on the client config. Required (non-empty)
	// for per_user_headers auth; ignored for all other auth types.
	per_user_header_keys?: string[];
	// token_exchange-only: audience/scopes the exchanged tokens are scoped to.
	// Required (with a non-empty audience) for token_exchange auth.
	token_exchange?: MCPTokenExchangeConfig;
	client_credentials?: MCPClientCredentialsConfig; // client_credentials only
	aws_sigv4?: MCPAWSSigV4Config; // aws_sigv4 only
	is_ping_available?: boolean;
	// Only meaningful when connection_type === "http": whether this client
	// maintains one persistent connection reused across every caller (true)
	// or connects fresh per call (nil/false, the default for newly created
	// clients — pre-existing clients were backfilled to true). SSE and STDIO
	// always behave as sticky regardless of this field.
	needs_session_stickiness?: boolean;
	// Server-set, read-only: true when the client was registered without an
	// admin credential check, so every connection to it must resolve to a
	// public address. Never cleared once set.
	require_public_target?: boolean;
	// Per-user auth types only (not openapi): each caller's tools are
	// discovered with their own credential, and the server keeps no admin
	// credential or tool list of its own.
	per_user_discovery?: boolean;
	// per_user_oauth only: a user's sign-in stands in when the admin sign-in
	// has expired. Missing reads as "inherit".
	last_user_credential?: MCPLastUserCredential;
	tool_pricing?: Record<string, number>;
	max_protocol_version?: string; // Per-client cap on the MCP protocol version ("" = use global, "auto" = newest)
	// Per-client override (0 = use global). API returns NANOSECONDS
	// (Go time.Duration), while updates send minutes — convert with
	// toolSyncIntervalToMinutes before showing or resending this value.
	tool_sync_interval?: number;
	tool_execution_timeout?: string | number; // Per-client tool execution timeout; API returns string e.g. "30s", UI sends integer seconds (0 = use global)
	max_instructions_length?: number; // Per-client cap on forwarded instructions in bytes (0 = use global)
	allowed_extra_headers?: string[]; // Allowlist of x-bf-eh-* headers forwarded to this MCP server. ["*"] = allow all.
	allow_by_default?: boolean; // When true, available to every caller not assigned this server explicitly, with all tools allowed; an explicit assignment overrides this
	disabled?: boolean; // When true, connection/workers are shut down; tools are unavailable until re-enabled
}

export interface MCPVKConfigResponse {
	virtual_key_id: string;
	virtual_key_name: string;
	tools_to_execute: string[];
}

// MCPClientCredential is the read-only view of the credential a server holds
// on its own behalf, as opposed to the per-caller credentials listed under
// MCP sessions: the single shared token for an oauth server, the retained
// admin token for per_user_oauth and token_exchange servers (used only to
// refresh the tool list), or the retained admin header values for a
// per_user_headers server. Never carries secret material: the refresh token
// is reported as present or absent, and header values only by name.
export interface MCPClientCredential {
	kind: "oauth" | "headers";
	// oauth: active | orphaned | needs_reauth. headers: active | orphaned | needs_update.
	status: "active" | "orphaned" | "needs_reauth" | "needs_update";
	// oauth only: why the status left active, as recorded when it flipped:
	// the provider's rejection of the last refresh (HTTP status plus the
	// OAuth error and description), a credential rotation, or a failed admin
	// exchange. Absent while active.
	status_reason?: string;
	// oauth only: access token expiry; absent when the provider did not report one.
	expires_at?: string | null;
	// oauth only: set once the access token has been refreshed or the
	// credential re-authorized at least once.
	last_refreshed_at?: string | null;
	// oauth only: whether the provider issued a refresh token. Always false for headers.
	has_refresh_token: boolean;
	// oauth only: scopes the provider reported at consent. Empty when the
	// provider omitted them from its token response.
	scopes?: string[];
	// headers only: names of the headers the stored admin values cover, sorted.
	header_keys?: string[];
	created_at: string;
	updated_at: string;
}

export interface MCPToolIcon {
	src: string;
	mimeType?: string;
	sizes?: string[];
	theme?: string;
}

// A tool as an MCP client lists it, with what its MCP server declares about it.
export interface MCPClientTool extends ToolFunction {
	title?: string;
	icons?: MCPToolIcon[];
	output_schema?: Record<string, unknown>;
	annotations?: {
		title?: string;
		readOnlyHint?: boolean;
		destructiveHint?: boolean;
		idempotentHint?: boolean;
		openWorldHint?: boolean;
	};
}

// A prompt, resource or resource template an MCP server lists. Prompt names carry the client prefix.
export interface MCPPrompt {
	name: string;
	title?: string;
	description?: string;
	arguments?: { name: string; description?: string; required?: boolean }[];
}

export interface MCPResource {
	uri: string;
	name: string;
	title?: string;
	description?: string;
	mimeType?: string;
}

export interface MCPResourceTemplate {
	uriTemplate: string;
	name: string;
	title?: string;
	description?: string;
	mimeType?: string;
}

export interface MCPClient {
	config: MCPClientConfig;
	tools: MCPClientTool[];
	prompts?: MCPPrompt[];
	resources?: MCPResource[];
	resource_templates?: MCPResourceTemplate[];
	state: MCPConnectionState;
	vk_configs: MCPVKConfigResponse[];
	// The failure behind a `state` other than healthy, as recorded by the
	// instance that served this request. Absent while healthy.
	last_failure?: MCPConnectionFailure;
	// Per-instance breakdown behind `state` in a distributed deployment
	// (instance ID -> that instance's own state and failure). Present when
	// instances disagree (`state` is then "degraded") and when they all
	// report unstable, so each instance's own reason is visible. Never
	// present in a single-instance deployment.
	node_states?: Record<string, MCPInstanceState>;
	// The credential this server holds on its own behalf. Absent for auth
	// types without one (none, headers) and for servers that have not
	// completed their one-time authorization yet.
	credential?: MCPClientCredential;
	// Set for a server with per_user_discovery on, whose `tools` are the names
	// seen in its callers' discoveries: how many of those discoveries include
	// each. Absent until a caller holds one.
	callers_by_tool?: Record<string, number>;
	// Present only while a user's sign-in is refreshing the tool list in place
	// of the expired admin sign-in.
	last_user_credential_in_use?: MCPLastUserCredentialInUse;
}

export interface CreateMCPClientRequest {
	name: string;
	description?: string; // One-line summary shown to models in code mode; at most 200 characters, no control characters
	endpoint_slug?: string; // Optional on create (derived from name when blank); immutable after
	is_code_mode_client?: boolean;
	server_type_on_slug?: MCPServerTypeOnSlug;
	connection_type: MCPConnectionType;
	connection_string?: SecretVar;
	stdio_config?: MCPStdioConfig;
	tls_config?: MCPTLSConfig;
	// openapi-only: the document (spec or spec_url), upstream and credentials.
	openapi_config?: MCPOpenAPIConfig;
	auth_type?: MCPAuthType;
	oauth_config?: OAuthConfig;
	tools_to_execute?: string[];
	tools_to_auto_execute?: string[];
	headers?: Record<string, SecretVar>;
	// per_user_headers-only: admin-declared header schema (names only).
	per_user_header_keys?: string[];
	// token_exchange-only: audience/scopes the exchanged tokens are scoped to.
	// Verification runs automatically as the signed-in admin (their own
	// identity-provider token is the exchange subject); sessions without one
	// (e.g. API-key auth) create the client in pending_verification.
	token_exchange?: MCPTokenExchangeConfig;
	client_credentials?: MCPClientCredentialsConfig; // client_credentials only
	aws_sigv4?: MCPAWSSigV4Config; // aws_sigv4 only
	// per_user_headers-only: a sample set of header values supplied by the
	// admin so the server can verify upstream + discover tools in the same
	// create call. Discarded after verification (never persisted). Mirrors
	// the per-user OAuth flow where the admin's temp access token plays
	// the analogous role. Ignored for all other auth types.
	user_headers?: Record<string, string>;
	is_ping_available?: boolean;
	// Only meaningful when connection_type === "http". See MCPClientConfig's
	// field doc for the full contract.
	needs_session_stickiness?: boolean;
	max_protocol_version?: string; // omitted or "" = follow the global setting, "auto" = newest supported
	// Allowlist of x-bf-eh-* headers forwarded to this MCP server. ["*"] = allow all.
	allowed_extra_headers?: string[];
	// Per-user auth types only (not openapi). See MCPClientConfig's field doc.
	per_user_discovery?: boolean;
	// per_user_oauth only. See MCPClientConfig's field doc.
	last_user_credential?: MCPLastUserCredential;
}

export interface OAuthFlowResponse {
	status: "pending_oauth";
	message: string;
	oauth_config_id: string;
	// Set by /reauthorize: the flow row driving this consent. Passed back on
	// status polls so they report the flow's own state instead of the config's
	// bootstrap status, which stays "authorized" for an already-verified client.
	flow_id?: string;
	authorize_url: string;
	expires_at: string;
	mcp_client_id: string;
}

export interface OAuthStatusResponse {
	id: string;
	status: "pending" | "authorized" | "failed" | "expired" | "revoked";
	created_at: string;
	flow_id?: string;
	flow_status?: string;
	token_id?: string;
	token_expires_at?: string;
	token_scopes?: string;
}

export interface MCPVKConfig {
	virtual_key_id: string;
	tools_to_execute: string[];
}

export interface UpdateMCPClientRequest {
	name?: string;
	description?: string; // Omitted = keep, "" = clear; at most 200 characters, no control characters
	is_code_mode_client?: boolean;
	server_type_on_slug?: MCPServerTypeOnSlug;
	headers?: Record<string, SecretVar>;
	// Set to a new list (including empty) to replace per-user-headers schema.
	// Omitted = preserve existing. When this list changes against the stored
	// value, the backend flips all existing user credential rows to
	// 'needs_update' so callers re-submit on next tool use.
	per_user_header_keys?: string[];
	tools_to_execute?: string[];
	tools_to_auto_execute?: string[];
	prompts_to_expose?: string[]; // ["*"] = all, [] = none; omitted = keep
	resources_to_expose?: string[]; // ["*"] = all, [] = none; omitted = keep
	is_ping_available?: boolean;
	// Only meaningful when connection_type === "http". Toggling this on an
	// existing client takes effect immediately: switching to true dials the
	// persistent connection now, switching to false closes it. See
	// MCPClientConfig's field doc for the full contract.
	needs_session_stickiness?: boolean;
	// Per-user auth types only (not openapi). Turning it on deletes the admin
	// credential and tool list the server keeps; turning it off deletes every
	// caller's discovery, and the server needs an admin credential again.
	per_user_discovery?: boolean;
	// per_user_oauth only. Omitted keeps the stored value.
	last_user_credential?: MCPLastUserCredential;
	tool_pricing?: Record<string, number>;
	tool_sync_interval?: number; // Per-client override in minutes (0 = use global)
	max_protocol_version?: string; // "" = use global, "auto" = newest
	tool_execution_timeout?: number; // Per-client tool execution timeout in seconds (0 = use global)
	max_instructions_length?: number; // Per-client cap on forwarded instructions in bytes (0 = use global)
	allowed_extra_headers?: string[]; // Allowlist of x-bf-eh-* headers forwarded to this MCP server. ["*"] = allow all.
	allow_by_default?: boolean; // When true, available to every caller not assigned this server explicitly, with all tools allowed; an explicit assignment overrides this
	disabled?: boolean; // Set to true to shut down connection/workers; false to reconnect
	tls_config?: MCPTLSConfig; // TLS configuration for HTTP/SSE connections
	oauth_config?: OAuthConfigUpdate; // Only supported for existing oauth/per_user_oauth clients (credential rotation)
	token_exchange?: MCPTokenExchangeConfig; // Only supported for existing token_exchange clients; omitted = preserve
	client_credentials?: MCPClientCredentialsConfig; // Only for existing client_credentials clients; replaced whole, omitted = preserve
	aws_sigv4?: MCPAWSSigV4Config; // Only for existing aws_sigv4 clients; replaced whole, omitted = preserve
	// openapi clients only: replaces the document and/or credentials (merged
	// onto the stored block; a redacted credential keeps the stored secret) and
	// rebuilds the server. Omitted = preserve.
	openapi_config?: MCPOpenAPIConfig;
	vk_configs?: MCPVKConfig[]; // When provided, replaces all VK assignments for this MCP client
}

// Pagination + filter params for MCP clients list
export interface GetMCPClientsParams {
	limit?: number;
	offset?: number;
	search?: string;
	server?: string;
	// Comma-separated exact-match filters (OR semantics), mirroring the library page.
	connection_type?: string; // http,sse,stdio
	auth_type?: string; // none,headers,oauth,per_user_oauth,per_user_headers,token_exchange,client_credentials,aws_sigv4
	state?: string; // connected,disconnected — resolved against live engine state
	virtual_keys?: string; // comma-separated VK IDs the client is assigned to
	// Boolean facets — omit for "no filter".
	code_mode?: boolean; // filters is_code_mode_client
	disabled?: boolean; // filters disabled status
	allowed_by_default?: boolean; // when true, include clients allowed by default
}

// Paginated response for MCP clients list
export interface GetMCPClientsResponse {
	clients: MCPClient[];
	count: number;
	total_count: number;
	limit: number;
	offset: number;
}

// Types for MCP Tool Selector component
export interface SelectedTool {
	mcpClientId: string;
	toolName: string;
}

// MCP Tool Spec for tool groups (matches backend schema)
export interface MCPToolSpec {
	mcp_client_id: string;
	tool_names: string[];
}

// ---------------------------------------------------------------------------
// MCP Library (synced catalog)
// ---------------------------------------------------------------------------

/** A single entry from the synced MCP server catalog (`mcp_library` table). */
export interface MCPLibraryEntry {
	id: number;
	slug: string;
	name: string;
	description?: string;
	category?: string;
	connection_type: MCPConnectionType;
	connection_url?: string;
	stdio_config?: MCPStdioConfig;
	auth_type?: MCPAuthType;
	required_header_keys?: string[];
	icon_url?: string;
	docs_url?: string;
	publisher?: string;
	tags?: string[];
	metadata?: Record<string, unknown>;
	/** "remote" for synced rows, "custom" for org-published entries. */
	source?: "remote" | "custom";
	/** True when an existing MCP client was installed from this entry (computed server-side). */
	installed?: boolean;
	created_at: string;
	updated_at: string;
}

/** Body for POST /api/mcp/library — publish a custom (org-internal) library entry. */
export interface CreateMCPLibraryEntryRequest {
	name: string;
	description?: string;
	category?: string;
	connection_type: MCPConnectionType;
	connection_url?: string;
	stdio_config?: MCPStdioConfig;
	auth_type?: MCPAuthType;
	required_header_keys?: string[];
	icon_url?: string;
	docs_url?: string;
	publisher?: string;
	tags?: string[];
}

export interface GetMCPLibraryParams {
	search?: string;
	category?: string;
	connection_type?: string;
	auth_type?: string;
	tags?: string;
	sort_by?: string;
	order?: string;
	limit?: number;
	offset?: number;
}

export interface GetMCPLibraryResponse {
	servers: MCPLibraryEntry[];
	count: number;
	total_count: number;
	limit: number;
	offset: number;
}

export interface MCPLibraryFilterData {
	categories: string[];
	connection_types: string[];
	auth_types: string[];
	tags: string[];
}