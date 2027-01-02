// Configuration types that match the Go backend structures

import { KnownProvidersNames } from "@/lib/constants/logs";
import { SecretVar } from "./schemas";

// Known provider names - all supported standard providers
export type KnownProvider = (typeof KnownProvidersNames)[number];

// Base provider names - all supported base providers
export const BaseProviderNames = ["openai", "anthropic", "cohere", "gemini", "bedrock", "replicate", "fireworks", "typesafe"] as const;

export type BaseProvider = (typeof BaseProviderNames)[number];

// Branded type for custom provider names to prevent collision with known providers
export type CustomProviderName = string & { readonly __brand: "CustomProviderName" };

// ModelProvider union - either known providers or branded custom providers
export type ModelProviderName = KnownProvider | CustomProviderName;

// Helper function to check if a provider name is a known provider
export const isKnownProvider = (provider: string): provider is KnownProvider => {
	return KnownProvidersNames.includes(provider.toLowerCase() as KnownProvider);
};

// ModelFamily matching Go's schemas.ModelFamily — 1st-tier family routing enum
export type ModelFamily =
	| "anthropic"
	| "openai"
	| "mistral"
	| "cohere"
	| "gemini"
	| "gemma"
	| "llama"
	| "imagen"
	| "veo"
	| "nova"
	| "titan";

export const ModelFamilyValues: ModelFamily[] = [
	"anthropic",
	"openai",
	"mistral",
	"cohere",
	"gemini",
	"gemma",
	"llama",
	"imagen",
	"veo",
	"nova",
	"titan",
];

// ServiceTier matching the request-side values of Go's schemas.BifrostServiceTier.
export type ServiceTier = "auto" | "default" | "flex" | "priority" | "fast" | "ultrafast";

// AliasConfig matching Go's schemas.AliasConfig.
// Go embeds AzureAliasCfg/VertexAliasCfg/BedrockAliasCfg/ReplicateAliasCfg as
// pointer structs which flatten on the wire — sub-config fields live at the
// top level of the JSON object.
export interface AliasConfig {
	model_id: string;
	model_name?: string;
	model_family?: ModelFamily;
	description?: string;
	region?: SecretVar;
	// Azure overrides
	api_version?: string;
	anthropic_version?: string;
	endpoint?: SecretVar;
	use_speech_endpoints?: boolean;
	use_voice_live_endpoints?: boolean;
	// Shared per-alias project override (Vertex GCP project; Bedrock / Bedrock Mantle
	// project sent via OpenAI-Project / anthropic-workspace-id). Kept top-level in Go
	// so the flat project_id key doesn't collide across embedded sub-configs.
	project_id?: SecretVar;
	// Vertex overrides
	project_number?: SecretVar;
	force_single_region?: boolean;
	vertex_endpoint?: VertexEndpoint;
	// Bedrock overrides
	inference_profile_arn?: SecretVar;
	// Replicate overrides
	use_deployments_endpoint?: boolean;
	// Baseten overrides
	deployment_url?: SecretVar;
	use_anthropic_endpoints?: boolean;
	use_openai_endpoints?: boolean;
	service_tier?: ServiceTier;
}

export interface VertexEndpoint {
	endpoint_id: string;
	format: "openai_chat";
	method?: "raw_predict" | "chat_completions";
}

// AzureKeyConfig matching Go's schemas.AzureKeyConfig
export interface AzureKeyConfig {
	endpoint: SecretVar;
	client_id?: SecretVar;
	client_secret?: SecretVar;
	tenant_id?: SecretVar;
	scopes?: string[];
	use_speech_endpoints?: boolean;
	use_voice_live_endpoints?: boolean;
}

export const DefaultAzureKeyConfig: AzureKeyConfig = {
	endpoint: { value: "", ref: "" },
	client_id: { value: "", ref: "" },
	client_secret: { value: "", ref: "" },
	tenant_id: { value: "", ref: "" },
	scopes: [],
	use_speech_endpoints: false,
	use_voice_live_endpoints: false,
} as const satisfies Required<AzureKeyConfig>;

// VertexAWSWorkloadIdentityConfig matching Go's schemas.VertexAWSWorkloadIdentityConfig:
// GCP Workload Identity Federation from the workload's AWS identity (EKS IRSA / Pod Identity, ...).
export interface VertexAWSWorkloadIdentityConfig {
	audience: SecretVar;
	service_account_email?: SecretVar;
	token_lifetime_seconds?: number;
	aws_region?: SecretVar;
	aws_role_arn?: SecretVar;
}

// GCSBucketConfig matching Go's schemas.GCSBucketConfig
export interface GCSBucketConfig {
	bucket_name: string;
	prefix?: string;
}

// BatchGCSConfig matching Go's schemas.BatchGCSConfig: the Cloud Storage buckets a Vertex key
// serves for file and batch operations. A key that lists none accepts any bucket.
export interface BatchGCSConfig {
	buckets?: GCSBucketConfig[];
}

// VertexKeyConfig matching Go's schemas.VertexKeyConfig
export interface VertexKeyConfig {
	project_id: SecretVar;
	project_number?: SecretVar;
	region: SecretVar;
	auth_credentials?: SecretVar;
	force_single_region?: boolean;
	use_session_routing?: boolean;
	use_native_structured_output?: boolean;
	aws_workload_identity?: VertexAWSWorkloadIdentityConfig;
	batch_gcs_config?: BatchGCSConfig;
}

// Seed for the "Workload Identity (AWS)" tab. The lifetime is left unset so the server default
// (3600s) applies unless the user types one.
export const DefaultVertexAWSWorkloadIdentityConfig: VertexAWSWorkloadIdentityConfig = {
	audience: { value: "", ref: "" },
	service_account_email: { value: "", ref: "" },
	aws_region: { value: "", ref: "" },
	aws_role_arn: { value: "", ref: "" },
} as const satisfies VertexAWSWorkloadIdentityConfig;

// aws_workload_identity is deliberately absent here: an empty block would otherwise be sent to
// the API on every save. The tab seeds it from DefaultVertexAWSWorkloadIdentityConfig on demand.
// batch_gcs_config is absent for the same reason: a key without a bucket list stays without one.
export const DefaultVertexKeyConfig: VertexKeyConfig = {
	project_id: { value: "", ref: "" },
	project_number: { value: "", ref: "" },
	region: { value: "", ref: "" },
	auth_credentials: { value: "", ref: "" },
	force_single_region: false,
	use_session_routing: false,
	use_native_structured_output: false,
} as const satisfies Required<Omit<VertexKeyConfig, "aws_workload_identity" | "batch_gcs_config">>;

export interface S3BucketConfig {
	bucket_name: string;
	prefix?: string;
	is_default?: boolean;
}

export interface BatchS3Config {
	buckets?: S3BucketConfig[];
	// With no buckets listed, lets virtual-key callers name any bucket the key's credentials reach.
	allow_any_bucket?: boolean;
}

// BedrockEndpoints matching Go's schemas.BedrockEndpoints. Each value is an interface VPC
// endpoint's DNS name, dialled instead of the public regional host for that AWS service.
export interface BedrockEndpoints {
	runtime?: SecretVar;
	control_plane?: SecretVar;
	mantle?: SecretVar;
	agent_runtime?: SecretVar;
	s3?: SecretVar;
}

// BedrockKeyConfig matching Go's schemas.BedrockKeyConfig
export interface BedrockKeyConfig {
	access_key?: SecretVar;
	secret_key?: SecretVar;
	session_token?: SecretVar;
	region?: SecretVar;
	arn?: SecretVar;
	project_id?: SecretVar;
	batch_s3_config?: BatchS3Config;
	endpoints?: BedrockEndpoints;
}

// Default BedrockKeyConfig
export const DefaultBedrockKeyConfig: BedrockKeyConfig = {
	access_key: { value: "", ref: "" },
	secret_key: { value: "", ref: "" },
	session_token: undefined as unknown as SecretVar,
	region: { value: "us-east-1", ref: "" },
	arn: { value: "", ref: "" },
	project_id: { value: "", ref: "" },
	batch_s3_config: undefined as unknown as BatchS3Config,
	endpoints: undefined as unknown as BedrockEndpoints,
} as const satisfies Required<BedrockKeyConfig>;

// BedrockMantleKeyConfig matching Go's schemas.BedrockMantleKeyConfig
export interface BedrockMantleKeyConfig {
	access_key?: SecretVar;
	secret_key?: SecretVar;
	session_token?: SecretVar;
	region?: SecretVar;
	role_arn?: SecretVar;
	external_id?: SecretVar;
	session_name?: SecretVar;
	project_id?: SecretVar;
	endpoints?: BedrockEndpoints;
}

// Default BedrockMantleKeyConfig
export const DefaultBedrockMantleKeyConfig: BedrockMantleKeyConfig = {
	access_key: { value: "", ref: "" },
	secret_key: { value: "", ref: "" },
	session_token: undefined as unknown as SecretVar,
	region: { value: "us-east-1", ref: "" },
	role_arn: undefined as unknown as SecretVar,
	external_id: undefined as unknown as SecretVar,
	session_name: undefined as unknown as SecretVar,
	project_id: undefined as unknown as SecretVar,
	endpoints: undefined as unknown as BedrockEndpoints,
} as const satisfies Required<BedrockMantleKeyConfig>;

// SageMakerEndpoints matching Go's schemas.SageMakerEndpoints: a runtime host override
// (interface VPC endpoint, FIPS or dual-stack) dialled instead of the public regional host.
export interface SageMakerEndpoints {
	runtime?: SecretVar;
}

// SageMakerKeyConfig matching Go's schemas.SageMakerKeyConfig
export interface SageMakerKeyConfig {
	access_key?: SecretVar;
	secret_key?: SecretVar;
	session_token?: SecretVar;
	region?: SecretVar;
	role_arn?: SecretVar;
	external_id?: SecretVar;
	session_name?: SecretVar;
	endpoints?: SageMakerEndpoints;
}

// Default SageMakerKeyConfig
export const DefaultSageMakerKeyConfig: SageMakerKeyConfig = {
	access_key: { value: "", ref: "" },
	secret_key: { value: "", ref: "" },
	session_token: undefined as unknown as SecretVar,
	region: { value: "us-east-1", ref: "" },
	role_arn: undefined as unknown as SecretVar,
	external_id: undefined as unknown as SecretVar,
	session_name: undefined as unknown as SecretVar,
	endpoints: undefined as unknown as SageMakerEndpoints,
} as const satisfies Required<SageMakerKeyConfig>;

// VLLMKeyConfig matching Go's schemas.VLLMKeyConfig
export interface VLLMKeyConfig {
	url: SecretVar;
	model_name: string;
}

// Default VLLMKeyConfig
export const DefaultVLLMKeyConfig: VLLMKeyConfig = {
	url: { value: "", ref: "" },
	model_name: "",
} as const satisfies Required<VLLMKeyConfig>;

// ReplicateKeyConfig matching Go's schemas.ReplicateKeyConfig
export interface ReplicateKeyConfig {
	use_deployments_endpoint: boolean;
}

// Default ReplicateKeyConfig
export const DefaultReplicateKeyConfig: ReplicateKeyConfig = {
	use_deployments_endpoint: false,
} as const satisfies Required<ReplicateKeyConfig>;

// OllamaKeyConfig matching Go's schemas.OllamaKeyConfig
export interface OllamaKeyConfig {
	url: SecretVar;
}

// Default OllamaKeyConfig
export const DefaultOllamaKeyConfig: OllamaKeyConfig = {
	url: { value: "", ref: "" },
} as const satisfies Required<OllamaKeyConfig>;

// SGLKeyConfig matching Go's schemas.SGLKeyConfig
export interface SGLKeyConfig {
	url: SecretVar;
}

// Default SGLKeyConfig
export const DefaultSGLKeyConfig: SGLKeyConfig = {
	url: { value: "", ref: "" },
} as const satisfies Required<SGLKeyConfig>;

// CloudflareKeyConfig matching Go's schemas.CloudflareKeyConfig
export interface CloudflareKeyConfig {
	account_id: SecretVar;
}

// Default CloudflareKeyConfig
export const DefaultCloudflareKeyConfig: CloudflareKeyConfig = {
	account_id: { value: "", ref: "" },
} as const satisfies Required<CloudflareKeyConfig>;

// CoreWeaveForgeKeyConfig matching Go's schemas.CoreWeaveForgeKeyConfig
export interface CoreWeaveForgeKeyConfig {
	project?: string;
}

// DatabricksKeyConfig matching Go's schemas.DatabricksKeyConfig
export interface DatabricksKeyConfig {
	workspace_url: SecretVar;
	api_format?: "auto" | "model_serving" | "ai_gateway";
	client_id?: SecretVar;
	client_secret?: SecretVar;
	forward_gateway_tags?: boolean;
	scopes?: string[];
	// UI-only discriminator; not sent to the API.
	_auth_type?: "pat" | "oauth_m2m";
}

// Default DatabricksKeyConfig
export const DefaultDatabricksKeyConfig: DatabricksKeyConfig = {
	workspace_url: { value: "", ref: "" },
	api_format: "auto",
	client_id: { value: "", ref: "" },
	client_secret: { value: "", ref: "" },
	forward_gateway_tags: false,
	scopes: [],
	_auth_type: "pat",
} as const satisfies Required<DatabricksKeyConfig>;

// GithubCopilotDeviceCode is what the operator enters on github.com to finish signing in.
export interface GithubCopilotDeviceCode {
	device_code: string;
	user_code: string;
	verification_uri: string;
	expires_in: number;
	interval: number;
}

// GithubCopilotSignInPollResult is one poll of the device flow. token is set when status is
// complete; the key form saves it as the key's value.
export interface GithubCopilotSignInPollResult {
	status: "pending" | "complete" | "expired" | "denied";
	interval?: number;
	token?: string;
	login?: string;
}

// OAuthKeyConfig matching Go's schemas.OAuthKeyConfig. Honoured by openai and by custom
// providers whose base_provider_type is openai: with an empty key value, Bifrost mints the
// bearer from the token endpoint and refreshes it before expiry.
export type OAuthGrantType = "client_credentials" | "jwt_bearer";
export type OAuthAuthStyle = "header" | "body";
export type OAuthSigningAlgorithm = "RS256" | "RS384" | "RS512" | "PS256" | "PS384" | "PS512" | "ES256" | "ES384" | "ES512";
export const OAuthSigningAlgorithms: OAuthSigningAlgorithm[] = [
	"RS256",
	"RS384",
	"RS512",
	"PS256",
	"PS384",
	"PS512",
	"ES256",
	"ES384",
	"ES512",
];
export interface OAuthKeyConfig {
	grant_type: OAuthGrantType;
	token_url: SecretVar;
	client_id?: SecretVar;
	client_secret?: SecretVar;
	private_key?: SecretVar;
	scopes?: string[];
	audience?: string;
	issuer?: string;
	subject?: string;
	key_id?: string;
	signing_algorithm?: OAuthSigningAlgorithm;
	auth_style?: OAuthAuthStyle;
	extra_params?: Record<string, string>;
	assertion_lifetime_seconds?: number;
	// UI-only discriminator; not sent to the API.
	_auth_type?: "api_key" | "oauth";
}

// Default OAuthKeyConfig
export const DefaultOAuthKeyConfig: OAuthKeyConfig = {
	grant_type: "client_credentials",
	token_url: { value: "", ref: "" },
	client_id: { value: "", ref: "" },
	client_secret: { value: "", ref: "" },
	private_key: { value: "", ref: "" },
	scopes: [],
	audience: "",
	issuer: "",
	subject: "",
	key_id: "",
	signing_algorithm: "RS256",
	auth_style: "header",
	extra_params: {},
	assertion_lifetime_seconds: 300,
	_auth_type: "api_key",
} as const satisfies Required<OAuthKeyConfig>;

// AnthropicWorkloadIdentityConfig matching Go's schemas.AnthropicWorkloadIdentityConfig. Bifrost
// exchanges the workload's OIDC identity token for a short-lived Anthropic access token; the key
// value stays empty.
export interface AnthropicWorkloadIdentityConfig {
	federation_rule_id: SecretVar;
	organization_id: SecretVar;
	service_account_id: SecretVar;
	workspace_id?: SecretVar;
	identity_source?: IdentitySource;
}

// IdentitySource matching Go's schemas.IdentitySource: where a federated key gets its identity
// token. Only the field for the chosen type is sent.
export type IdentitySourceType = "file" | "inline";
export interface IdentitySource {
	type: IdentitySourceType;
	path?: SecretVar;
	token?: SecretVar;
}

// AnthropicKeyConfig matching Go's schemas.AnthropicKeyConfig. Honoured by anthropic and by
// custom providers whose base_provider_type is anthropic.
export interface AnthropicKeyConfig {
	workload_identity?: AnthropicWorkloadIdentityConfig;
	// UI-only discriminator; not sent to the API.
	_auth_type?: "api_key" | "workload_identity";
}

// Seed for the "Workload Identity" tab, so its inputs are controlled from the first keystroke.
export const DefaultAnthropicWorkloadIdentityConfig: AnthropicWorkloadIdentityConfig = {
	federation_rule_id: { value: "", ref: "" },
	organization_id: { value: "", ref: "" },
	service_account_id: { value: "", ref: "" },
	workspace_id: { value: "", ref: "" },
	identity_source: { type: "file", path: { value: "", ref: "" }, token: { value: "", ref: "" } },
} as const satisfies Required<AnthropicWorkloadIdentityConfig>;

// Key structure matching Go's schemas.Key
export interface ModelProviderKey {
	id: string;
	name: string;
	value?: SecretVar;
	models?: string[];
	blacklisted_models?: string[];
	weight: number;
	enabled?: boolean;
	use_for_batch_api?: boolean;
	// The key's own content-logging decision: absent/null inherits, true forces content off, false forces it on.
	disable_content_logging?: boolean | null;
	use_anthropic_endpoints?: boolean;
	use_openai_endpoints?: boolean;
	service_tier?: ServiceTier | null;
	aliases?: Record<string, AliasConfig>;
	azure_key_config?: AzureKeyConfig;
	vertex_key_config?: VertexKeyConfig;
	bedrock_key_config?: BedrockKeyConfig;
	bedrock_mantle_key_config?: BedrockMantleKeyConfig;
	sagemaker_key_config?: SageMakerKeyConfig;
	vllm_key_config?: VLLMKeyConfig;
	replicate_key_config?: ReplicateKeyConfig;
	ollama_key_config?: OllamaKeyConfig;
	sgl_key_config?: SGLKeyConfig;
	databricks_key_config?: DatabricksKeyConfig;
	cloudflare_key_config?: CloudflareKeyConfig;
	coreweave_forge_key_config?: CoreWeaveForgeKeyConfig;
	oauth_key_config?: OAuthKeyConfig;
	anthropic_key_config?: AnthropicKeyConfig;
	config_hash?: string; // Present when config is synced from config.json
	status?: "unknown" | "success" | "list_models_failed";
	description?: string;
}

// Default ModelProviderKey
export const DefaultModelProviderKey: ModelProviderKey = {
	id: "",
	name: "",
	value: {
		value: "",
		ref: "",
	},
	models: [],
	blacklisted_models: [],
	weight: 1.0,
	enabled: true,
};

// NetworkConfig matching Go's schemas.NetworkConfig
export interface NetworkConfig {
	base_url?: string;
	is_key_less?: boolean;
	extra_headers?: Record<string, string>;
	extra_headers_secret_vars?: Record<string, SecretVar>; // Response only: extra_headers as SecretVar objects
	default_request_timeout_in_seconds: number;
	max_retries: number;
	retry_backoff_initial: number; // Duration in milliseconds
	retry_backoff_max: number; // Duration in milliseconds
	insecure_skip_verify?: boolean;
	ca_cert_pem?: SecretVar;
	stream_idle_timeout_in_seconds?: number;
	keep_alive_timeout_in_seconds?: number;
	max_conns_per_host?: number;
	enforce_http2?: boolean;
	http2_ping_interval_in_seconds?: number;
	beta_header_overrides?: Record<string, boolean>;
	allow_private_network?: boolean;
}

// ConcurrencyAndBufferSize matching Go's schemas.ConcurrencyAndBufferSize
export interface ConcurrencyAndBufferSize {
	concurrency: number;
	buffer_size: number;
}

// Proxy types matching Go's schemas.ProxyType
export type ProxyType = "none" | "http" | "socks5" | "environment";

// ProxyConfig matching Go's schemas.ProxyConfig
export interface ProxyConfig {
	type: ProxyType;
	url?: SecretVar;
	username?: SecretVar;
	password?: SecretVar;
	ca_cert_pem?: SecretVar;
}

// Request types matching Go's schemas.RequestType
export type RequestType =
	| "list_models"
	| "model_retrieve"
	| "text_completion"
	| "text_completion_stream"
	| "chat_completion"
	| "chat_completion_stream"
	| "responses"
	| "responses_stream"
	| "responses_retrieve"
	| "responses_delete"
	| "responses_cancel"
	| "responses_input_items"
	| "embedding"
	| "rerank"
	| "decisions"
	| "speech"
	| "speech_stream"
	| "transcription"
	| "transcription_stream"
	| "image_generation"
	| "image_generation_stream"
	| "image_edit"
	| "image_edit_stream"
	| "image_variation"
	| "ocr"
	| "ocr_stream"
	| "video_generation"
	| "video_edit"
	| "video_retrieve"
	| "video_download"
	| "video_delete"
	| "video_list"
	| "video_remix"
	| "count_tokens"
	| "batch_create"
	| "batch_list"
	| "batch_retrieve"
	| "batch_cancel"
	| "batch_delete"
	| "batch_results"
	| "file_upload"
	| "file_list"
	| "file_retrieve"
	| "file_delete"
	| "file_content"
	| "mcp_tool_execution"
	| "container_create"
	| "container_list"
	| "container_retrieve"
	| "container_delete"
	| "container_file_create"
	| "container_file_list"
	| "container_file_retrieve"
	| "container_file_content"
	| "container_file_delete"
	| "passthrough"
	| "passthrough_stream"
	| "websocket_responses"
	| "realtime"
	| "live";

// AllowedRequests matching Go's schemas.AllowedRequests
export interface AllowedRequests {
	text_completion: boolean;
	text_completion_stream: boolean;
	chat_completion: boolean;
	chat_completion_stream: boolean;
	responses: boolean;
	responses_stream: boolean;
	responses_retrieve?: boolean;
	responses_delete?: boolean;
	responses_cancel?: boolean;
	responses_input_items?: boolean;
	embedding: boolean;
	speech: boolean;
	speech_stream: boolean;
	transcription: boolean;
	transcription_stream: boolean;
	image_generation: boolean;
	image_generation_stream: boolean;
	image_edit: boolean;
	image_edit_stream: boolean;
	image_variation: boolean;
	ocr?: boolean;
	ocr_stream?: boolean;
	count_tokens: boolean;
	list_models: boolean;
	model_retrieve?: boolean;
	rerank: boolean;
	decisions?: boolean;
	video_generation: boolean;
	video_edit: boolean;
	video_retrieve: boolean;
	video_download: boolean;
	video_delete: boolean;
	video_list: boolean;
	video_remix: boolean;
	passthrough?: boolean;
	passthrough_stream?: boolean;
	websocket_responses: boolean;
	realtime: boolean;
	live?: boolean;
}

// CustomProviderConfig matching Go's schemas.CustomProviderConfig
export interface CustomProviderConfig {
	base_provider_type: KnownProvider;
	is_key_less?: boolean;
	does_not_send_done_marker?: boolean;
	wait_for_usage?: boolean;
	allowed_requests?: AllowedRequests;
	request_path_overrides?: Record<string, string>;
}

// OpenAIConfig holds OpenAI-specific provider configuration.
export interface OpenAIConfig {
	disable_store?: boolean;
	exclude_chatgpt_passthrough_from_limits?: boolean;
}

// CacheControlInjectionPoint names one place to add a cache breakpoint.
// A point must set role, index, or both; a point with neither matches nothing.
export interface CacheControlInjectionPoint {
	location: "message";
	role?: "system" | "developer" | "user" | "assistant";
	// Negative values count from the end, so -1 is the last message.
	index?: number;
}

// PromptCacheConfig opts a provider into synthesizing cache breakpoints for requests
// that carry none. Off by default; requests that already carry their own markers are
// never modified.
export interface PromptCacheConfig {
	auto_inject?: boolean;
	ttl?: string;
	cache_control_injection_points?: CacheControlInjectionPoint[];
}

// InjectedTool is one MCP tool Bifrost adds to every chat and responses request for the
// provider and executes server side when the model calls it. name is what the model
// sees: it replaces a client tool of the same name, and web_search also replaces native
// web search.
export interface InjectedTool {
	name: string;
	mcp_client_name: string;
	tool_name: string;
}

// PassthroughRouteRule allows the routes that match path; empty methods match any method.
export interface PassthroughRouteRule {
	methods?: string[];
	path: string;
}

// What happens to the upstream call when the client disconnects; absent means cancel.
export type ClientDisconnectMode = "cancel" | "complete" | "complete_if_billed";

export interface ClientDisconnectPolicy {
	unary?: ClientDisconnectMode;
	stream?: ClientDisconnectMode;
}

// PassthroughPolicy limits the routes a provider's passthrough endpoint forwards. Absent
// means every route on a built-in provider and none on a custom one; an empty list means none.
export interface PassthroughPolicy {
	allowed_routes: PassthroughRouteRule[];
}

// Which requests the raw request/response toggles apply to
export type RawRequestResponseMode = "all" | "errors_only";

// ProviderConfig matching Go's lib.ProviderConfig
export interface ProviderModel {
	provider: string;
	model: string;
}

export interface SafeguardsClassifier {
	classifier: ProviderModel;
	reviewer: ProviderModel;
}

export interface ModelProviderConfig {
	network_config?: NetworkConfig;
	concurrency_and_buffer_size?: ConcurrencyAndBufferSize;
	proxy_config?: ProxyConfig;
	send_back_raw_request?: boolean;
	send_back_raw_response?: boolean;
	store_raw_request_response?: boolean;
	ignore_provider_cost?: boolean;
	raw_request_response_mode?: RawRequestResponseMode;
	custom_provider_config?: CustomProviderConfig;
	openai_config?: OpenAIConfig;
	safeguards_classifier?: SafeguardsClassifier | null;
	prompt_cache?: PromptCacheConfig;
	injected_tools?: InjectedTool[] | null;
	passthrough?: PassthroughPolicy | null;
	on_client_disconnect?: ClientDisconnectPolicy | null;
	status?: "unknown" | "success" | "list_models_failed";
	description?: string;
}

// ProviderResponse matching Go's ProviderResponse
export interface ModelProvider extends ModelProviderConfig {
	name: ModelProviderName;
	provider_status: ProviderStatus;
	config_hash?: string; // Present when config is synced from config.json
}

// ListProvidersResponse matching Go's ListProvidersResponse
export interface ListProvidersResponse {
	providers?: ModelProvider[];
	total: number;
}

// AddProviderRequest matching Go's AddProviderRequest
export interface AddProviderRequest {
	provider: ModelProviderName;
	network_config?: NetworkConfig;
	concurrency_and_buffer_size?: ConcurrencyAndBufferSize;
	proxy_config?: ProxyConfig;
	send_back_raw_request?: boolean;
	send_back_raw_response?: boolean;
	store_raw_request_response?: boolean;
	ignore_provider_cost?: boolean;
	raw_request_response_mode?: RawRequestResponseMode;
	custom_provider_config?: CustomProviderConfig;
	openai_config?: OpenAIConfig;
	safeguards_classifier?: SafeguardsClassifier | null;
	prompt_cache?: PromptCacheConfig;
	injected_tools?: InjectedTool[] | null;
	passthrough?: PassthroughPolicy | null;
	on_client_disconnect?: ClientDisconnectPolicy | null;
}

// UpdateProviderRequest matching Go's UpdateProviderRequest
export interface UpdateProviderRequest {
	network_config: NetworkConfig;
	concurrency_and_buffer_size: ConcurrencyAndBufferSize;
	proxy_config?: ProxyConfig;
	send_back_raw_request?: boolean;
	send_back_raw_response?: boolean;
	store_raw_request_response?: boolean;
	ignore_provider_cost?: boolean;
	raw_request_response_mode?: RawRequestResponseMode;
	custom_provider_config?: CustomProviderConfig;
	openai_config?: OpenAIConfig;
	safeguards_classifier?: SafeguardsClassifier | null;
	prompt_cache?: PromptCacheConfig;
	injected_tools?: InjectedTool[] | null;
	passthrough?: PassthroughPolicy | null;
	on_client_disconnect?: ClientDisconnectPolicy | null;
}

export interface CreateProviderKeyRequest extends ModelProviderKey {}

export interface UpdateProviderKeyRequest extends ModelProviderKey {}

export interface ListProviderKeysResponse {
	keys: ModelProviderKey[];
	total: number;
}

// BifrostErrorResponse matching Go's schemas.BifrostError
export interface BifrostErrorResponse {
	event_id?: string;
	type?: string;
	is_bifrost_error: boolean;
	status_code?: number;
	error: {
		message: string;
		type?: string;
		code?: string;
		param?: string;
	};
}

// LatestReleaseResponse matching Go's LatestReleaseResponse
export interface LatestReleaseResponse {
	name: string;
	changelogUrl: string;
}

export interface FrameworkConfig {
	id: number;
	pricing_url: string;
	pricing_sync_interval: number;
	model_parameters_url: string;
	mcp_library_url?: string;
	mcp_library_sync_interval?: number;
	/** Seconds between background re-fetches of each provider's model list. 0 disables it. */
	live_models_sync_interval?: number;
	/** OpenAPI spec /v1/mcp builds its tools from; empty reads dev's openapi-oss.json. */
	openapi_url?: string;
	/** Artificial Analysis key for capability scores on /v1/models; redacted by the server. Unset turns them off. */
	artificial_analysis_api_key?: SecretVar;
	/** Seconds between capability score refreshes while a key is set. */
	capability_scores_sync_interval?: number;
}

/** Seconds between capability score refreshes when the user has not set one. */
export const DEFAULT_CAPABILITY_SCORES_SYNC_INTERVAL = 21600;
/** Smallest capability scores refresh interval the server accepts, in seconds. */
export const MIN_CAPABILITY_SCORES_SYNC_INTERVAL = 3600;

/** Seconds between background model-list refreshes when the user has not set one. */
export const DEFAULT_LIVE_MODELS_SYNC_INTERVAL = 3600;
/** Sentinel for "never refresh the model list in the background". */
export const LIVE_MODELS_SYNC_DISABLED = 0;
/** Server-side floor for a non-zero live models sync interval, in seconds. */
export const MIN_LIVE_MODELS_SYNC_INTERVAL = 60;

// Auth config
export interface AuthConfig {
	admin_username: SecretVar;
	admin_password: SecretVar;
	is_enabled: boolean;
	/** Write-only: the operator-configured setup token (setup_token in config.json or the
	 *  BIFROST_SETUP_TOKEN env var). Required when this PUT request creates the very first
	 *  admin account, and also accepted instead of current_password to confirm a change made
	 *  while dashboard auth is disabled. Never persisted or returned by GET /api/config. */
	setup_token?: string;
	/** Write-only: the stored admin password. Required (unless setup_token is sent) to re-enable
	 *  dashboard auth or change the admin credentials while auth is disabled, because that request
	 *  reaches the server without any credential check. Never persisted or returned. */
	current_password?: string;
}

// Global proxy type (for global proxy configuration, not per-provider)
export type GlobalProxyType = "http" | "socks5" | "tcp";

// Global proxy configuration matching Go's tables.GlobalProxyConfig
export interface GlobalProxyConfig {
	enabled: boolean;
	type: GlobalProxyType;
	url: string;
	username?: string;
	password?: string;
	ca_cert_pem?: string;
	no_proxy?: string;
	timeout?: number;
	skip_tls_verify?: boolean;
	enable_for_scim: boolean;
	enable_for_inference: boolean;
	enable_for_api: boolean;
}

// Default GlobalProxyConfig
export const DefaultGlobalProxyConfig: GlobalProxyConfig = {
	enabled: false,
	type: "http",
	url: "",
	username: "",
	password: "",
	no_proxy: "",
	timeout: 30,
	skip_tls_verify: false,
	enable_for_scim: false,
	enable_for_inference: false,
	enable_for_api: false,
};

// Global header filter configuration matching Go's tables.GlobalHeaderFilterConfig
// Controls which headers with the x-bf-eh-* prefix are forwarded to LLM providers
export interface GlobalHeaderFilterConfig {
	allowlist?: string[]; // If non-empty, only these headers are allowed
	denylist?: string[]; // Headers to always block
}

// Default GlobalHeaderFilterConfig
export const DefaultGlobalHeaderFilterConfig: GlobalHeaderFilterConfig = {
	allowlist: [],
	denylist: [],
};

// Restart required configuration
export interface RestartRequiredConfig {
	required: boolean;
	reason?: string;
}

// Bifrost Config
export type PluginSpanFilterMode = "include" | "exclude";

export interface PluginSpanFilter {
	mode: PluginSpanFilterMode;
	plugins: string[];
}

export type ObjectStorageTagTable = "logs" | "mcp_logs" | "agent_logs" | "relay_logs";

// One tag on a stored log object: its value comes from a log field, or is the literal or env.VAR in value.
export interface ObjectStorageTagSpec {
	key: string;
	field?: string;
	value?: SecretVar;
}

// A table left out keeps its default tags; an empty list writes no tags.
export type ObjectStorageTags = Partial<Record<ObjectStorageTagTable, ObjectStorageTagSpec[]>>;

export interface ObjectStorageTagCatalogEntry {
	fields: { name: string; enterprise?: boolean }[];
	defaults: ObjectStorageTagSpec[];
}

export interface BifrostConfig {
	client_config: CoreConfig;
	framework_config: FrameworkConfig;
	auth_config?: AuthConfig;
	proxy_config?: GlobalProxyConfig;
	restart_required?: RestartRequiredConfig;
	is_db_connected: boolean;
	is_cache_connected: boolean;
	is_logs_connected: boolean;
	is_object_storage_connected?: boolean;
	object_storage_tag_catalog?: Record<ObjectStorageTagTable, ObjectStorageTagCatalogEntry>;
	is_git_available: boolean;
	skills_marketplace_base_url?: string;
	auth_token?: string;
	metadata?: Record<string, unknown>;
	env_label?: string;
	disable_onboarding?: boolean;
	agent_gateway?: {
		grpc_base_domain: string;
		grpc_port: number;
	};
}

export interface CompatConfig {
	convert_text_to_chat: boolean;
	convert_chat_to_responses: boolean;
	should_drop_params: boolean;
	should_convert_params: boolean;
	azure_deepseek: boolean;
	force_reasoning_only_models_to_responses: boolean;
	convert_decision_to_responses: boolean;
}

// Per-execution code mode limits; an omitted or 0 field uses the server default.
export interface MCPCodeModeLimits {
	max_source_bytes?: number;
	max_steps?: number;
	max_memory_bytes?: number;
	max_log_bytes?: number;
	max_tool_calls?: number;
	max_value_bytes?: number;
	max_nesting_depth?: number;
}

// Core Bifrost configuration types
// How far an upstream MCP server's initialize `instructions` travel: dropped, forwarded on
// the /mcp gateway handshake, or additionally injected into LLM requests.
export interface CoreConfig {
	drop_excess_requests: boolean;
	initial_pool_size: number;
	prometheus_labels: string[];
	enable_logging: boolean;
	disable_content_logging: boolean;
	retain_content_in_object_storage: boolean;
	object_storage_tags?: ObjectStorageTags;
	allow_per_request_content_storage_override: boolean;
	allow_per_request_raw_override: boolean;
	allow_direct_keys: boolean;
	// Grace period after a virtual key rotation during which the previous value
	// still authenticates. API returns int64 nanoseconds; writes accept a Go
	// duration string like "5m". 0 = old value stops working immediately.
	vk_rotation_cooldown?: number | string;
	disable_db_pings_in_health: boolean;
	dump_errors_in_console_logs: boolean;
	disable_bifrost_user_agent?: boolean;
	log_retention_days: number;
	enforce_auth_on_inference: boolean;
	dual_credential_conflict_behavior?: "error" | "prefer_vk" | "prefer_idp";
	safeguards_classifier?: SafeguardsClassifier | null;
	// Thresholds for gateway review, 1 to 100; null or unset means 50.
	safeguards_classifier_threshold?: number | null;
	safeguards_reviewer_threshold?: number | null;
	extra_fields_placement?: "body" | "headers";
	allowed_origins: string[];
	allowed_headers: string[];
	max_request_body_size_mb: number;
	compat: CompatConfig;
	mcp_agent_depth: number;
	mcp_tool_execution_timeout: number;
	mcp_code_mode_binding_level?: string;
	mcp_tool_sync_interval: number;
	mcp_max_protocol_version?: string; // "" or "auto" = newest; omitted on save keeps the stored value
	mcp_server_max_protocol_version?: string; // cap on what Bifrost's /mcp serves; "" or "auto" = newest
	mcp_disable_auto_tool_inject: boolean;
	mcp_max_instructions_per_client: number;
	mcp_max_instructions_total: number;
	mcp_openapi_max_spec_mb: number;
	bifrost_url?: SecretVar;
	bifrost_mcp_allow_writes?: boolean;
	mcp_code_mode_limits?: MCPCodeModeLimits;
	mcp_enable_temp_token_auth: boolean;
	mcp_last_user_credential: boolean;
	mcp_oauth_private_allowlist?: string[];
	mcp_oauth_return_url_allowlist?: string[];
	a2a_private_allowlist?: string[];
	async_job_result_ttl: number;
	required_headers: string[];
	logging_headers: string[];
	whitelisted_routes: string[];
	hide_deleted_virtual_keys_in_filters: boolean;
	// Default for virtual keys without an explicit delete_after_expire: the daily
	// cleanup job deletes them once expired.
	delete_expired_virtual_keys: boolean;
	// Restrict provider objects (files, batches, containers, live sessions, ...) to the
	// virtual key that created them.
	enforce_vk_object_ownership: boolean;
	// Enterprise: a user's first access profile does not create a virtual key for them.
	skip_access_profile_user_virtual_key_creation?: boolean;
	// Enterprise: losing the last access profile does not delete the user's virtual keys.
	skip_access_profile_user_virtual_key_deletion?: boolean;
	// Enterprise: whether team, business unit and customer access profiles add to ("union", shown as
	// Extend) or cap ("intersect", shown as Restrict) what a user may reach, like a project's access rule.
	entity_access_profile_mode?: "union" | "intersect";
	// Request types excluded from Logs and Dashboard reads. Logs are still stored.
	hidden_request_types: string[];
	// Embedded tokenizer families ("anthropic", "deepseek", "llama2", "llama3", "all") used to
	// estimate a cancelled stream's usage. Empty counts every model with o200k_base / cl100k_base.
	usage_estimation_tokenizers?: string[];
	routing_chain_max_depth: number;
	header_filter_config?: GlobalHeaderFilterConfig;
	mcp_external_client_url?: SecretVar;
	mcp_client_metadata_url?: SecretVar;
	// How Bifrost names itself to upstream MCP authorization servers; empty uses the defaults.
	mcp_oauth_client_name?: string;
	mcp_oauth_client_uri?: string;
	mcp_oauth_logo_uri?: string;
	skills_external_client_url?: SecretVar;
	a2a_external_client_url?: SecretVar;
	a2a_store_raw_request_response?: boolean;
	mcp_server_auth_mode?: "headers" | "both" | "oauth";
	oauth2_server_config?: {
		issuer_url?: SecretVar;
		browser_base_url?: SecretVar; // where browsers sign in when MCP clients use another hostname; unset means issuer_url
		additional_issuer_urls?: SecretVar[]; // further issuers, each picked by the request's hostname
		auth_code_ttl?: number;
		access_token_ttl?: number;
		allowed_redirect_uris?: string[];
		disable_vk_identity?: boolean;
		// Client gateways, one block per coding client, served under /gateway/<client>.
		gateways?: {
			claude_code?: {
				enabled?: boolean;
				// Claude Code managed-settings.json served at /gateway/claude-code/managed/settings; absent = no managed policy.
				managed_settings?: Record<string, unknown> | null; // null: no managed policy
				telemetry?: ClientGatewayTelemetry;
			};
		};
	};
}

export { DefaultCoreConfig } from "./coreConfigDefaults";

// Semantic cache configuration types
interface BaseCacheConfig {
	ttl: number;
	threshold: number;
	conversation_history_threshold?: number;
	exclude_system_prompt?: boolean;
	cache_by_model: boolean;
	cache_by_provider: boolean;
	disable_identity_scoping?: boolean;
	vector_store_namespace?: string;
	default_cache_key?: string;
	created_at?: string;
	updated_at?: string;
}

export interface DirectCacheConfig extends BaseCacheConfig {
	dimension: 1;
	provider?: "";
	embedding_model?: "";
}

export interface ProviderBackedCacheConfig extends BaseCacheConfig {
	provider: ModelProviderName;
	embedding_model: string;
	dimension: number;
}

export type CacheConfig = DirectCacheConfig | ProviderBackedCacheConfig;

export interface EditorCacheConfig extends BaseCacheConfig {
	provider?: ModelProviderName;
	embedding_model?: string;
	dimension?: number;
}

// Maxim configuration types
export interface MaximConfig {
	api_key: string;
	log_repo_id: string;
}

// Form-specific custom provider config that allows any string for base_provider_type
export interface FormCustomProviderConfig extends Omit<CustomProviderConfig, "base_provider_type"> {
	base_provider_type: string;
}

// Form-specific provider type that allows any string for name
export interface FormModelProvider extends Omit<ModelProvider, "name" | "custom_provider_config"> {
	name: string;
	custom_provider_config?: FormCustomProviderConfig;
}

// Utility types for form handling
export interface ProviderFormData {
	provider: FormModelProvider;
	keys: ModelProviderKey[];
	network_config?: {
		baseURL?: string;
		defaultRequestTimeoutInSeconds: number;
		maxRetries: number;
	};
	concurrency_and_buffer_size?: {
		concurrency: number;
		bufferSize: number;
	};
	custom_provider_config?: FormCustomProviderConfig;
}

// Status types
export type ProviderStatus = "active" | "error" | "deleted";

// Client gateway telemetry forwarding. Endpoints and header values come back from
// the API as SecretVar objects and are sent as plain strings ("env.X" for a reference).
export interface ClientGatewayTelemetry {
	enabled?: boolean;
	destinations?: {
		endpoint?: SecretVar | string;
		headers?: Record<string, SecretVar | string>;
	}[];
	drop_attributes?: string[];
}