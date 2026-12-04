import type { TokenExchangeConfig } from "./mcp";
import type { UserSummary, VirtualKeySummary } from "./mcpSessions";
import type { SecretVar } from "./schemas";

// token_exchange and per_user_oauth are runtime auth only; card discovery never carries a caller identity.
export type AgentAuthType = "none" | "headers" | "oauth" | "token_exchange" | "per_user_oauth";

export interface AgentOAuthConfig {
	provider_url?: string;
	discovery_url?: string;
	token_url?: string;
	client_id?: SecretVar;
	client_secret?: SecretVar;
	scopes?: string[];
	resource?: string;
}

// Mirrors core/schemas.AgentPerUserOAuth: how each caller signs in at the
// agent's authorization server.
export interface AgentPerUserOAuthConfig {
	authorization_server_metadata_url?: string;
	authorize_url?: string;
	token_url?: string;
	registration_url?: string;
	client_id?: SecretVar;
	client_secret?: SecretVar;
	scopes?: string[];
	resource?: string;
	use_client_metadata_document?: boolean;
}

export interface AgentTLSConfig {
	insecure_skip_verify?: boolean;
	ca_cert_pem?: SecretVar;
	client_cert_pem?: SecretVar;
	client_key_pem?: SecretVar;
}

// Mirrors core/schemas.UpstreamAuth. Card and runtime authentication use the
// same shape but remain independent fields on every request.
export interface AgentUpstreamAuth {
	type: AgentAuthType;
	headers?: Record<string, SecretVar>;
	oauth?: AgentOAuthConfig;
	token_exchange?: TokenExchangeConfig; // token_exchange only
	per_user_oauth?: AgentPerUserOAuthConfig; // per_user_oauth only
	security_schemes?: string[];
	advanced?: boolean;
	tls?: AgentTLSConfig;
}

export interface AgentSecurityScheme {
	definition?: Record<string, unknown>;
	name: string;
	type: "apiKey" | "http" | "oauth2" | "openIdConnect" | "mutualTLS" | string;
	description?: string;
	in?: "header" | "query" | "cookie";
	header?: string;
	scheme?: string;
	bearer_format?: string;
	authorization_url?: string;
	token_url?: string;
	scopes?: string[];
	flow?: "authorization_code" | "client_credentials" | "implicit" | "device_code" | string;
	oauth2_metadata_url?: string;
	openid_connect_url?: string;
	pkce_required?: boolean;
}

// Outer entries are alternatives (OR). Scheme names within one entry are a
// compound requirement (AND), matching normalized A2A security requirements.
export type AgentSecurityRequirements = string[][];

export interface InspectAgentCardRequest {
	agent_card_url: string;
	discovery_auth?: AgentUpstreamAuth;
}

export interface InspectedAgentInterface {
	url: string;
	protocol_binding: string;
	protocol_version: string;
	tenant?: string;
}

export interface InspectedAgentSkill {
	id: string;
	name: string;
	description?: string;
	tags?: string[];
	examples?: string[];
	input_modes?: string[];
	output_modes?: string[];
	security_requirements?: AgentSecurityRequirements;
	security_requirement_details?: Record<string, string[]>[];
}

export interface InspectedAgentExtension {
	uri: string;
	description?: string;
	required?: boolean;
	params?: Record<string, unknown>;
}

export interface InspectAgentCardResponse {
	card?: Record<string, unknown>;
	signatures?: Record<string, unknown>[];
	security_requirement_details?: Record<string, string[]>[];
	name?: string;
	description?: string;
	version?: string;
	provider?: string;
	provider_url?: string;
	documentation_url?: string;
	icon_url?: string;
	interfaces?: InspectedAgentInterface[];
	capabilities: Record<string, boolean>;
	default_input_modes?: string[];
	default_output_modes?: string[];
	skills?: InspectedAgentSkill[];
	extensions?: InspectedAgentExtension[];
	signature_count: number;
	security_schemes: AgentSecurityScheme[];
	security_requirements: AgentSecurityRequirements;
	warnings?: string[];
}

export interface AgentRegistrationView {
	name: string;
	agent_card_url: string;
	enabled: boolean;
	allow_by_default: boolean;
	forward_accepted_credential: boolean;
	forward_accepted_credential_overrides_auth: boolean;
	discovery_auth?: AgentUpstreamAuth;
	runtime_auth?: AgentUpstreamAuth;
	credential_origins?: string[];
	allowed_caller_headers: string[];
	denied_caller_headers?: string[];
	virtual_key_ids?: string[];
	// Identity-provider client the agent calls Bifrost with (Enterprise); unique across agents.
	idp_client_id?: string;
	created_at: string;
	updated_at: string;
}

export interface AgentPushConfigView {
	agent_name: string;
	tenant?: string;
	task_id: string;
	config_id: string;
	url: string;
	created_at: string;
	updated_at: string;
}

export interface AgentPushConfigFilters {
	agent_names?: string[];
	task_id?: string;
	config_id?: string;
	url?: string;
	limit: number;
	offset: number;
}

export interface GetAgentPushConfigsResponse {
	push_configs: AgentPushConfigView[];
	agent_names: string[];
	count: number;
	total_count: number;
	limit: number;
	offset: number;
}

// One row of GET /api/agents/connections: a caller's connection to a
// per_user_oauth agent, or a sign-in still in progress.
export interface AgentConnection {
	id: string;
	kind: "connection" | "sign_in";
	agent_name: string;
	auth_mode: "user" | "vk";
	user_id?: string;
	user?: UserSummary | null;
	virtual_key?: VirtualKeySummary | null;
	status: "active" | "needs_reauth" | "pending" | string;
	status_reason?: string;
	scopes?: string[];
	expires_at?: string;
	last_refreshed_at?: string;
	created_at: string;
	can_reconnect: boolean;
	can_revoke: boolean;
}

export interface AgentConnectionFilters {
	agent?: string[];
	auth_mode?: ("user" | "vk")[];
	status?: string[];
	user_id?: string[];
	limit: number;
	offset: number;
}

export interface GetAgentConnectionsResponse {
	connections: AgentConnection[];
	total: number;
	limit: number;
	offset: number;
}

export interface AgentSignInStartResponse {
	flow_id: string;
	authorize_url: string;
}

export interface GetAgentsResponse {
	agents: AgentRegistrationView[];
	count: number;
}

export interface CreateAgentRequest {
	name: string;
	agent_card_url: string;
	enabled?: boolean;
	allow_by_default: boolean;
	forward_accepted_credential: boolean;
	forward_accepted_credential_overrides_auth: boolean;
	discovery_auth?: AgentUpstreamAuth;
	runtime_auth?: AgentUpstreamAuth;
	virtual_key_ids?: string[];
	credential_origins?: string[];
	// Caller headers forwarded upstream; defaults to ["*"] when omitted, [] forwards none.
	allowed_caller_headers?: string[];
	// Caller headers never forwarded, even when allowed.
	denied_caller_headers?: string[];
	// Identity-provider client ID (Enterprise); "" clears it.
	idp_client_id?: string;
}

// PUT is a full replacement. Every field, including empty collections, must be
// sent or the stored value is removed. The exceptions are the caller header
// lists and the identity-provider client ID: an omitted value keeps its stored value.
export type UpdateAgentRequest = Omit<CreateAgentRequest, "name" | "enabled"> & {
	agent_card_url: string;
	enabled: boolean;
};