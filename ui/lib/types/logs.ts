// Types for the logs interface based on BifrostResponse schema

import { DBKey, VirtualKey } from "./governance";

// Speech and Transcription types
export interface VoiceConfig {
	speaker: string;
	voice: string;
}

export interface SpeechInput {
	input: string;
}

export interface TranscriptionInput {
	file: string; // base64 encoded (send empty string when using input_audio)
}

export interface AudioTokenDetails {
	text_tokens: number;
	audio_tokens: number;
}

export interface AudioLLMUsage {
	input_tokens: number;
	input_tokens_details?: AudioTokenDetails;
	output_tokens: number;
	total_tokens: number;
}

export interface TranscriptionWord {
	word: string;
	start: number;
	end: number;
}

export interface TranscriptionSegment {
	id: number;
	seek: number;
	start: number;
	end: number;
	text: string;
	tokens: number[];
	temperature: number;
	avg_logprob: number;
	compression_ratio: number;
	no_speech_prob: number;
}

export interface TranscriptionLogProb {
	token: string;
	logprob: number;
	bytes: number[];
}

export interface TranscriptionUsage {
	type: string; // "tokens" or "duration"
	input_tokens?: number;
	input_token_details?: AudioTokenDetails;
	output_tokens?: number;
	total_tokens?: number;
	seconds?: number; // For duration-based usage
}

export interface BifrostSpeech {
	usage?: AudioLLMUsage;
	audio: string; // base64 encoded audio data
}

export interface BifrostTranscribe {
	text: string;
	logprobs?: TranscriptionLogProb[];
	usage?: TranscriptionUsage;
	// Non-streaming specific fields
	task?: string; // e.g., "transcribe"
	language?: string; // e.g., "english"
	duration?: number; // Duration in seconds
	words?: TranscriptionWord[];
	segments?: TranscriptionSegment[];
}

// Model and related types for list models response
export interface Model {
	id: string;
	canonical_slug?: string;
	name?: string;
	normalized_name?: string;
	alias?: string;
	created?: number;
	context_length?: number;
	max_input_tokens?: number;
	max_output_tokens?: number;
	architecture?: Architecture;
	pricing?: Pricing;
	top_provider?: TopProvider;
	per_request_limits?: PerRequestLimits;
	supported_parameters?: string[];
	default_parameters?: DefaultParameters;
	hugging_face_id?: string;
	description?: string;
	owned_by?: string;
	supported_methods?: string[];
}

export interface Architecture {
	modality?: string;
	tokenizer?: string;
	instruct_type?: string;
	input_modalities?: string[];
	output_modalities?: string[];
}

export interface Pricing {
	prompt?: string;
	completion?: string;
	request?: string;
	image?: string;
	web_search?: string;
	internal_reasoning?: string;
	input_cache_read?: string;
	input_cache_write?: string;
}

export interface TopProvider {
	is_moderated?: boolean;
	context_length?: number;
	max_completion_tokens?: number;
}

export interface PerRequestLimits {
	prompt_tokens?: number;
	completion_tokens?: number;
}

export interface DefaultParameters {
	temperature?: number;
	top_p?: number;
	frequency_penalty?: number;
}

// Message content types
export type MessageContentType =
	| "text"
	| "file"
	| "image_url"
	| "input_audio"
	| "input_text"
	| "input_file"
	| "output_text"
	| "refusal"
	| "reasoning";

export interface ContentBlock {
	type: MessageContentType;
	text?: string;
	image_url?: {
		url: string;
		detail?: string;
	};
	file?: {
		file_data?: string;
		file_url?: string;
		file_id?: string;
		filename?: string;
		file_type?: string;
	};
	input_audio?: {
		data: string;
		format?: string;
	};
}

export type ChatMessageContent = string | ContentBlock[];

export interface ChatMessage {
	role: "assistant" | "user" | "system" | "chatbot" | "tool";
	content: ChatMessageContent;
	tool_call_id?: string;
	refusal?: string;
	annotations?: Annotation[];
	tool_calls?: ToolCall[]; // For backward compatibility, tool calls are now in the content
	reasoning?: string;
	reasoning_details?: ReasoningDetails[];
	audio?: ChatAudioMessageAudio;
}

export interface ChatAudioMessageAudio {
	id: string;
	data: string;
	expires_at: number;
	transcript: string;
}

export interface ReasoningDetails {
	index: number;
	type: "reasoning.summary" | "reasoning.encrypted" | "reasoning.text";
	summary?: string;
	text?: string;
	signature?: string;
	data?: string;
}

export interface BifrostEmbedding {
	index: number;
	object: string;
	embedding: string | number[] | number[][];
}

export interface EmbeddingMediaPart {
	data?: string;
	url?: string;
	mime_type?: string;
	filename?: string;
}

export interface EmbeddingContentPart {
	type: "text" | "image" | "audio" | "file" | "video" | "tokens";
	text?: string;
	image?: EmbeddingMediaPart;
	audio?: EmbeddingMediaPart;
	file?: EmbeddingMediaPart;
	video?: EmbeddingMediaPart;
	video_config?: {
		start_offset_sec?: number;
		end_offset_sec?: number;
		interval_sec?: number;
	};
	tokens?: number[];
}

export type EmbeddingContent = EmbeddingContentPart[];

export interface EmbeddingInputItem {
	content: EmbeddingContent;
	params?: {
		encoding_format?: string;
		dimensions?: number;
		task_type?: string;
		title?: string;
		auto_truncate?: boolean;
	};
}

export interface RerankDocument {
	text: string;
	id?: string;
	meta?: Record<string, unknown>;
}

export interface RerankResult {
	index: number;
	relevance_score: number;
	document?: RerankDocument;
}

export interface BifrostImageGenerationData {
	url?: string;
	b64_json?: string;
	revised_prompt?: string;
	index?: number;
}

export interface ImageMessageData {
	url?: string;
	b64_json?: string;
	prompt?: string;
	revised_prompt?: string;
	index?: number;
	output_format?: string;
}

export interface OCRDocument {
	type: "document_url" | "image_url";
	document_url?: string;
	image_url?: string;
}

export interface OCRPageImage {
	id: string;
	top_left_x: number;
	top_left_y: number;
	bottom_right_x: number;
	bottom_right_y: number;
	image_base64?: string;
}

export interface OCRPageDimensions {
	dpi: number;
	height: number;
	width: number;
}

export interface OCRPage {
	index: number;
	markdown: string;
	images?: OCRPageImage[];
	dimensions?: OCRPageDimensions;
}

export interface OCRUsageInfo {
	pages_processed: number;
	doc_size_bytes: number;
}

export interface BifrostOCRResponse {
	model: string;
	pages: OCRPage[];
	usage_info?: OCRUsageInfo;
	document_annotation?: string;
}

export interface BifrostImageGenerationOutput {
	id?: string;
	created?: number;
	model?: string;
	data: BifrostImageGenerationData[];
	background?: string;
	output_format?: string;
	quality?: string;
	size?: string;
	usage?: {
		input_tokens?: number;
		total_tokens?: number;
		output_tokens?: number;
	};
}

export interface VideoCreateError {
	code?: string;
	message?: string;
}

export interface ContentFilterInfo {
	filtered_count?: number;
	reasons?: string[];
}

export interface VideoObject {
	id: string;
	object: string;
	model: string;
	status: string;
	created_at: number;
	completed_at?: number;
	expires_at?: number;
	progress?: number;
	prompt: string;
	remixed_from_video_id?: string;
	seconds?: string;
	size: string;
	error?: VideoCreateError;
	url?: string;
}

export interface VideoOutput {
	type: string;
	url?: string;
	base64?: string;
	content_type?: string;
}
export interface BifrostVideoGenerationOutput {
	videos: VideoOutput[];
	id?: string;
	completed_at?: number;
	created_at?: number;
	error?: VideoCreateError;
	expires_at?: number;
	model?: string;
	object?: string;
	progress?: number;
	prompt?: string;
	remixed_from_video_id?: string;
	seconds?: string;
	size?: string;
	status?: string;
	content_filter?: ContentFilterInfo;
}

// A GPT Live session's typed log payload: how it ran, what was said, and what the backend did.
export interface LiveSessionLog {
	transport?: string;
	provider_session_id?: string;
	voice_seconds: number;
	voice_cost?: number;
	backend_cost?: number;
	transcript?: LiveTranscriptLine[];
	delegations?: LiveDelegationLog[];
}

export interface LiveTranscriptLine {
	role: string;
	text: string;
	start_ms?: number;
	end_ms?: number;
}

export interface LiveDelegationLog {
	delegation_id?: string;
	request_id: string;
	response_ids?: string[];
	model: string;
	started_ms?: number;
	usage?: LLMUsage;
	cost?: number;
	output?: ResponsesMessage[];
	error?: string;
}

export interface BifrostVideoDownloadOutput {
	video_id: string;
	content_type?: string;
}

export interface BifrostVideoDeleteOutput {
	id: string;
	deleted: boolean;
	object?: string;
}

export interface BifrostVideoListOutput {
	object: string;
	data: VideoObject[];
	first_id?: string;
	has_more?: boolean;
	last_id?: string;
}

// Tool related types
export interface FunctionParameters {
	type: string;
	description?: string;
	required?: string[];
	properties?: Record<string, unknown>;
	enum?: string[];
	additionalProperties?: boolean;
}

export interface Function {
	name: string;
	description?: string;
	parameters?: FunctionParameters;
	strict?: boolean;
}

export interface Tool {
	id?: string;
	type: string;
	function: Function;
}

export interface FunctionCall {
	name?: string;
	arguments: string; // stringified JSON
}

export interface ToolCall {
	type?: string;
	id?: string;
	function: FunctionCall;
	custom?: { name?: string; input?: string };
}

// Model parameters types
export interface ModelParameters {
	tool_choice?: unknown; // Can be string or object
	tools?: Tool[];
	instructions?: string;
	temperature?: number;
	top_p?: number;
	top_k?: number;
	max_tokens?: number;
	stop_sequences?: string[];
	presence_penalty?: number;
	frequency_penalty?: number;
	parallel_tool_calls?: boolean;
	extra_params?: Record<string, unknown>;
}

// Token usage types
export interface TokenDetails {
	cached_read_tokens?: number;
	cached_write_tokens?: number;
	audio_tokens?: number;
}

export interface CompletionTokensDetails {
	reasoning_tokens?: number;
	audio_tokens?: number;
	accepted_prediction_tokens?: number;
	rejected_prediction_tokens?: number;
}

export interface LLMUsage {
	prompt_tokens: number;
	completion_tokens: number;
	total_tokens: number;
	audio_seconds?: number;
	prompt_tokens_details?: TokenDetails;
	completion_tokens_details?: CompletionTokensDetails;
}

// Cost breakdown types mirror schemas.BifrostCost: input + output + additional
// reconcile to total. The sub-detail objects are present only when the usage
// payload was retained (absent for OCR, offloaded, content-hidden, and list rows,
// which still carry the top-level input/output/additional/total split).
export interface InputCostDetails {
	text_cost?: number;
	audio_cost?: number;
	image_cost?: number;
	cached_read_cost?: number;
	cached_write_cost?: number;
	request_cost?: number; // flat per-request / OCR per-page / container per-session
}

export interface OutputCostDetails {
	text_cost?: number;
	audio_cost?: number;
	image_cost?: number;
	reasoning_cost?: number;
	citation_cost?: number;
	search_queries_cost?: number;
	avatar_cost?: number; // Azure Voice Live avatar time
}

export interface AdditionalCostDetails {
	guardrail_cost?: number; // guardrail judge-call cost
	mcp_cost?: number; // MCP tool-execution cost
	routing_cost?: number; // routing-classification call cost
	semantic_cache_cost?: number; // semantic-cache embedding-lookup cost
}

export interface CostBreakdown {
	input_cost?: number;
	input_cost_details?: InputCostDetails;
	output_cost?: number;
	output_cost_details?: OutputCostDetails;
	additional_cost?: number;
	additional_cost_details?: AdditionalCostDetails;
	total_cost?: number;
}

export interface CacheMetadata {
	cache_hit: boolean;
	cache_id?: string;
	hit_type?: string;
	requested_provider?: string;
	requested_model?: string;
	provider_used?: string;
	model_used?: string;
	input_tokens?: number;
	threshold?: number;
	similarity?: number;
}

export interface BatchRequestCounts {
	total: number;
	completed: number;
	failed: number;
	succeeded?: number; // Anthropic-specific
	expired?: number; // Anthropic-specific
	canceled?: number; // Anthropic-specific
	pending?: number; // Anthropic-specific
}

export interface BatchModelBreakdown {
	model: string;
	request_count: number;
	usage: LLMUsage;
	cost?: number; // Absent when this model hasn't priced yet (e.g. no batch rate at settlement time)
}

export interface BatchAccountingDebug {
	model_breakdowns?: Record<string, BatchModelBreakdown>;
	cost?: number; // Mirrors the settled price on a row that isn't itself the aggregate cost row
	parse_error_count?: number; // Result rows the provider returned that could not be parsed; their usage is not in this row
	incomplete?: boolean; // The row's total is known to under-state the batch (unpriced usage and/or parse errors)
}

// Batch detail for batch rows. `accounting` is present only on the aggregate
// cost row written when a settled batch is priced.
/** Video-kind detail on a log row. `accounting` is set only on the aggregate cost
 * row a settled video writes, which is what tells it apart from the submission it
 * settles — the two are otherwise identical but for a cost. */
export interface VideoDebug {
	video_id?: string;
	status?: string; // Provider video lifecycle status, e.g. "queued" / "completed"
	accounting?: VideoAccountingDebug;
}

export interface VideoAccountingDebug {
	seconds?: number;
	size?: string;
	output_count?: number;
	incomplete?: boolean;
}

export interface BatchDebug {
	batch_id?: string;
	status?: string; // Provider batch lifecycle status, e.g. "in_progress" / "completed"
	endpoint?: string; // Provider batch endpoint the batch ran against; absent on rows written before it was persisted
	request_counts?: BatchRequestCounts;
	accounting?: BatchAccountingDebug;
}

export interface GuardrailJudgeCall {
	phase?: string;
	rule_id?: number;
	rule_name?: string;
	guardrail_name?: string;
	guardrail_provider?: string;
	action?: string;
	reason?: string;
	judge_provider?: string;
	judge_model?: string;
	prompt_tokens?: number;
	completion_tokens?: number;
	total_tokens?: number;
	// External guardrail service calls report vendor usage units instead of
	// tokens, plus their USD cost at the vendor's list price. The cost is
	// display-only: it is never part of the request cost or budgets.
	usage_units?: Record<string, number>;
	estimated_cost?: number;
}

// GuardrailMatch is one rule match recorded in guardrail_debug: a detect-only
// flag (detections) or a block (interventions). Assessments are sanitized
// policy categories, never matched text.
export interface GuardrailMatch {
	phase?: string;
	rule_id?: number;
	rule_name?: string;
	profile_id?: number; // Guardrail profile that matched; guardrail_name is its name.
	guardrail_name?: string;
	guardrail_provider?: string;
	reason?: string;
	assessments?: string[];
	// Detections only: what the guardrail did (detect, block, redact,
	// transform), and enforced=false when an output-monitor rule recorded the
	// match without acting on it.
	action?: GuardrailDetectionAction;
	enforced?: boolean;
}

export type GuardrailDetectionAction = "detect" | "block" | "redact" | "transform";

export interface GuardrailMetadata {
	judge_calls?: GuardrailJudgeCall[];
	detections?: GuardrailMatch[];
	interventions?: GuardrailMatch[];
}

// GuardrailMatchAction is what a guardrail did for one recorded match, as shown
// to users; the logs API's guardrail_actions filter takes the same values.
export type GuardrailMatchAction = "blocked" | "redacted" | "monitored" | "detected";

export interface RoutingCall {
	request_type?: string;
	provider_used?: string;
	model_used?: string;
	input_tokens?: number;
	// Present for token-generating classifiers; request_type selects the pricing mode.
	output_tokens?: number;
	count_toward_budgets?: boolean;
}

export interface RoutingMetadata {
	// One entry per billable semantic embed or classifier call, including decision-model calls.
	calls?: RoutingCall[];
}

// Error types
export interface ErrorField {
	type?: string;
	code?: string;
	message: string;
	error?: unknown;
	param?: unknown;
	event_id?: string;
}

export interface BifrostError {
	event_id?: string;
	type?: string;
	is_bifrost_error: boolean;
	status_code?: number;
	error: ErrorField;
	extra_fields?: BifrostErrorExtraFields;
}

// Subset of Go's schemas.BifrostErrorExtraFields that the UI reads. raw_response holds the
// provider's error body as received, which is the only place the reason survives when the
// provider's error shape does not match what its parser expected.
export interface BifrostErrorExtraFields {
	raw_response?: unknown;
	raw_request?: unknown;
	latency?: number;
}

// Citation and Annotation types
export interface Citation {
	start_index: number;
	end_index: number;
	title: string;
	url?: string;
	sources?: unknown;
	type?: string;
}

export interface Annotation {
	type: string;
	url_citation: Citation;
}

export interface PluginLogEntry {
	plugin_name: string;
	level: "debug" | "info" | "warn" | "error";
	message: string;
	timestamp: number;
}

export interface ImageEditInput {
	images?: Array<{ image: string | null }> | null; // null when stripped by large-payload threshold
	prompt: string;
}

export interface ImageVariationInput {
	image: { image: string | null }; // image bytes null when stripped by large-payload threshold
}

// Main LogEntry interface matching backend
export interface KeyAttemptRecord {
	attempt: number;
	key_id: string;
	key_name: string;
	fail_reason?: string | null; // why the key failed; null on a served attempt and on a cancelled one
	failure_class?: string | null; // what the attempt told Bifrost (e.g. rate_limit, timeout, cancelled); null on a served attempt
	status_code?: number | null; // the status the class was derived from
}

export interface RedactionMapping {
	input?: Record<string, string>;
	output?: Record<string, string>;
}

// One slice of Bifrost overhead, attributed to a span (or group of spans) by
// self-time. duration_us is microseconds. Buckets come in chronological order and
// summing them gives an independent measure of overhead vs the overhead_latency
// number (which is total minus the upstream socket accumulator).
export interface OverheadBucket {
	name: string; // e.g. "key.selection", "plugin.governance", "transport/core"
	duration_us: number;
}

// Params of a passthrough row (object "passthrough" / "passthrough_stream"). parsed_type,
// base_provider and model_params are present only when the gateway parsed the raw bodies.
export interface PassthroughLogParams {
	method?: string;
	path?: string;
	raw_query?: string;
	status_code?: number;
	model?: string;
	parsed_type?: string; // typed request kind the bodies were parsed as, e.g. "chat_completion"
	base_provider?: string; // wire format of a custom provider, when it differs from the row's provider
	model_params?: ModelParameters; // model parameters parsed from the request body
	multipart_summary?: boolean; // request body is a summary of the form fields and file sizes, not the raw upload
}

export type SafeguardVerdict = "flagged" | "not_flagged" | "unavailable";

export interface LogSafeguards {
	requested?: boolean; // Tool calls in this response were sent for review
	stage?: number; // 1 classifier, 2 reviewer; set on classifier rows only
	outcome?: SafeguardVerdict;
	tool_uses?: Record<string, SafeguardVerdict>; // Tool use ID -> verdict
	safeguards_sent?: boolean; // The request sent to the provider carried safeguards
	safeguard_results_received?: boolean; // The provider's response carried safeguard_results
	scores?: Record<string, SafeguardScores>; // Tool use ID -> the severities each stage that ran gave it
}

export interface SafeguardScores {
	classifier?: number; // Stage 1 severity, 0 to 100
	reviewer?: number; // Stage 2 severity, 0 to 100
}

export interface LogEntry {
	id: string;
	object: string; // text.completion, chat.completion, embedding, audio.speech, audio.transcription
	is_passthrough?: boolean; // came through a passthrough route; object is the inferred type, or passthrough when none is known
	parent_request_id?: string;
	timestamp: string; // ISO string format from Go time.Time
	provider: string;
	model: string;
	alias?: string; // Set when model was resolved via alias mapping; the original name the caller used
	canonical_model_name?: string; // Canonical model name configured on the resolved alias, when set
	alias_model_family?: string; // Model family configured on the resolved alias, when set
	// Model that actually produced the response when the provider swapped models inside a
	// single call (Anthropic server-side fallback). Distinct from fallback_index, which
	// counts Bifrost's own cross-provider failover attempts.
	server_side_fallback_model?: string;
	served_model?: string;
	number_of_retries: number;
	fallback_index: number;
	attempt_trail?: KeyAttemptRecord[]; // Per-attempt key selection history
	selected_key_id?: string | null;
	selected_prompt_id?: string; // Selected prompt ID (prompts plugin)
	selected_prompt_name?: string; // Resolved prompt display name (prompts plugin)
	selected_prompt_version?: string; // Resolved prompt version number as string (prompts plugin)
	team_name?: string;
	team_id?: string;
	customer_name?: string;
	customer_id?: string;
	business_unit_id?: string;
	business_unit_name?: string;
	team_ids?: string[];
	team_names?: string[];
	customer_ids?: string[];
	customer_names?: string[];
	business_unit_ids?: string[];
	business_unit_names?: string[];
	// Every organization record the request is attributed to, as "<entity_type>:<id>".
	entity_ids?: string[];
	project_id?: string;
	project_name?: string;
	user_id?: string;
	user_name?: string;
	user_email?: string;
	virtual_key_id?: string;
	virtual_key_name?: string;
	routing_engines_used?: string[];
	model_router_id?: string; // The model router that took the request
	model_router_name?: string;
	complexity_tier?: string; // Complexity tier used for routing ("SIMPLE", "MEDIUM", "COMPLEX"); absent when no router classified the request
	complexity_mechanism?: string; // How the complexity tier was classified ("semantic", "decision", "llm", "session", "skipped"); absent when no router classified the request
	complexity_score?: number; // Classifier score: the semantic classifier's similarity to the nearest reference phrase
	session_id?: string; // Raw opaque session ID resolved by Bifrost for key stickiness and request correlation
	routing_engine_logs?: string; // Human-readable routing decision logs
	plugin_logs?: string; // JSON string of plugin execution logs grouped by plugin name
	selected_key?: DBKey;
	virtual_key?: VirtualKey;
	input_history: ChatMessage[];
	responses_input_history: ResponsesMessage[];
	content_summary?: string;
	output_message?: ChatMessage;
	responses_output?: ResponsesMessage[];
	// Each entry is either a bare EmbeddingContent or an item carrying its own params.
	embedding_input?: (EmbeddingContent | EmbeddingInputItem)[];
	embedding_output?: BifrostEmbedding[];
	rerank_output?: RerankResult[];
	ocr_input?: OCRDocument;
	ocr_output?: BifrostOCRResponse;
	image_generation_output?: BifrostImageGenerationOutput;
	video_generation_output?: BifrostVideoGenerationOutput;
	video_retrieve_output?: BifrostVideoGenerationOutput;
	video_download_output?: BifrostVideoDownloadOutput;
	video_list_output?: BifrostVideoListOutput;
	video_delete_output?: BifrostVideoDeleteOutput;
	live_session?: LiveSessionLog;
	params?: ModelParameters;
	speech_input?: SpeechInput;
	transcription_input?: TranscriptionInput;
	image_generation_input?: { prompt: string };
	image_edit_input?: ImageEditInput;
	image_variation_input?: ImageVariationInput;
	video_generation_input?: { prompt: string };
	speech_output?: BifrostSpeech;
	transcription_output?: BifrostTranscribe;
	list_models_output?: Model[];
	tools?: Tool[];
	tool_calls?: ToolCall[];
	tool_call_names?: string[]; // Distinct function names the response called; kept on the row even when content is offloaded
	latency?: number;
	upstream_latency?: number; // provider socket time across all attempts, ms
	overhead_latency?: number; // Bifrost overhead (total minus upstream), ms
	overhead_breakdown?: OverheadBucket[]; // per-span self-time decomposition of overhead (microseconds)
	token_usage?: LLMUsage;
	cache_debug?: CacheMetadata;
	batch_debug?: BatchDebug;
	video_debug?: VideoDebug;
	guardrail_debug?: GuardrailMetadata;
	routing_metadata?: RoutingMetadata;
	cost?: number; // Cost in dollars (total cost of the request - includes cache lookup cost and also guardrail judge calls)
	cost_breakdown?: CostBreakdown; // Per-category split (input/output/additional); present whenever cost is
	// Served billing tier, denormalized onto the log row so cost recomputation can reprice
	// at the rates the request was actually served at. OpenAI: "priority" / "fast" / "flex" / "ultrafast" / "default".
	service_tier?: string;
	status: string; // "success", "error", "processing", or "cancelled"
	stop_reason?: string; // Why the model stopped: "stop", "length", "content_filter", "tool_calls", etc.
	error_details?: BifrostError;
	stream: boolean; // true if this was a streaming response
	created_at: string; // ISO string format from Go time.Time - when the log was first created
	raw_request?: string; // Raw provider request
	raw_response?: string; // Raw provider response
	content_hidden?: boolean; // true when content logging was disabled for this request, so no content is served back
	content_withheld?: boolean; // true when the caller lacks Logs:ViewContent, so the server stripped content from this response
	is_large_payload_request?: boolean; // true if request used large payload streaming
	is_large_payload_response?: boolean; // true if response used large payload streaming
	passthrough_request_body?: string; // Raw passthrough request body (UTF-8)
	passthrough_response_body?: string; // Raw passthrough response body (UTF-8)
	metadata?: Record<string, string>; // JSON metadata (e.g., isAsyncRequest)
	safeguards?: LogSafeguards; // Gateway safeguard review: verdicts on a reviewed row, the stage on a classifier row
	redaction_mapping?: RedactionMapping; // Phase-scoped placeholder-to-original mappings, present only when caller has Logs:Reveal
	user_agent?: string; // Raw HTTP User-Agent of the calling client
	client_ip?: string; // Caller IP: leftmost X-Forwarded-For, else X-Real-IP, else the TCP peer
	app?: string; // Backend-detected client app
	// Aggregates over this log's fallback children (rows whose parent_request_id
	// equals this log's id). Present only on roots_only list responses.
	child_count?: number;
	children_cost?: number;
	children_tokens?: number;
	// Aggregates over this log's session (rows sharing its session_id). Present
	// only on the root of a collapsed session in a grouped list response. The
	// count excludes this row; the totals include it.
	session_child_count?: number;
	session_total_cost?: number;
	session_total_tokens?: number;
}

// A log row as rendered by the logs table. These markers are set when a row is
// injected below an expanded parent in the grouped view; they never come from
// the API. __chainChild covers any nested row so the table can indent it,
// __rowKind says which expansion produced it, and __depth separates a session
// member (1) from a fallback attempt under that member (2). __turn is a session
// member's position in its session (the root is turn 1), and __isLast marks the
// last sibling so the tree branch can close. __parentIsLast does the same for
// the session member a depth-2 row hangs from.
export type DisplayLogEntry = LogEntry & {
	__chainChild?: boolean;
	__rowKind?: "chain-child" | "session-member";
	__depth?: 1 | 2;
	__turn?: number;
	__isLast?: boolean;
	__parentIsLast?: boolean;
};

export interface LogFilters {
	/** IANA zone calendar periods and histogram days follow; the zone the user picked when unset. */
	timezone?: string;
	providers?: string[];
	models?: string[];
	aliases?: string[];
	/** Exact lookup on the log primary key (which is the request ID). Bypasses the time range. */
	request_id?: string;
	parent_request_id?: string;
	selected_key_ids?: string[];
	virtual_key_ids?: string[];
	routing_rule_ids?: string[]; // Routing rule IDs from older links; the API filters by the router each ID maps to
	model_router_ids?: string[]; // Requests a model router took
	routing_engine_used?: string[]; // For filtering by routing engine (routing-rule, governance, loadbalancing)
	status?: string[];
	stop_reasons?: string[]; // For filtering by stop reason (stop, length, content_filter, refusal, tool_calls, etc.)
	tool_call_names?: string[]; // Requests whose response called any of these function names
	// Requests with one recorded guardrail match meeting every guardrail filter set: what the guardrail did,
	// its rule and profile ids, and the phase. Values within one filter are OR-ed.
	guardrail_actions?: GuardrailMatchAction[];
	guardrail_rule_ids?: string[];
	guardrail_profile_ids?: string[];
	guardrail_phases?: string[];
	complexity_tiers?: string[]; // For filtering by routing complexity tier (SIMPLE, MEDIUM, COMPLEX)
	complexity_mechanisms?: string[]; // For filtering by complexity decision mechanism (semantic, decision, llm, session, skipped)
	agent_names?: string[]; // Registered Agents whose context IDs correlate the matching logs
	session_id?: string; // Exact session ID used for key stickiness and request correlation
	agent_correlation_id?: string; // Exact Agent correlation ID shared across related protocol activity
	objects?: string[]; // For filtering by request type (chat.completion, text.completion, embedding)
	start_time?: string; // RFC3339 format
	end_time?: string; // RFC3339 format
	period?: string; // "1h","6h","24h","7d","30d","today","this_week","this_month"; resolved server-side, takes precedence over start_time/end_time
	min_latency?: number;
	max_latency?: number;
	min_cost?: number;
	max_cost?: number;
	min_tokens?: number;
	max_tokens?: number;
	missing_cost_only?: boolean;
	safeguard_classifier_only?: boolean; // Only safeguard classifier calls
	cache_hit_types?: string[]; // For filtering by local-cache hit type ("direct", "semantic")
	content_search?: string;
	metadata_filters?: Record<string, string[]>; // metadata key to accepted values: any value per key, every key
	user_ids?: string[];
	team_ids?: string[];
	customer_ids?: string[];
	business_unit_ids?: string[];
	// Organization records as "<entity_type>:<id>", sent as repeated entity= params and ANDed.
	entity?: string[];
	project_ids?: string[];
	topic_ids?: string[]; // Warp topics the request was filed under
	apps?: string[]; // Backend-detected client apps
	user_agents?: string[]; // Raw User-Agent strings; kept for backward compatibility/debug filtering
}

export interface Pagination {
	limit: number;
	offset: number;
	sort_by: "timestamp" | "latency" | "tokens" | "cost";
	order: "asc" | "desc";
}

export interface LogStats {
	total_requests: number;
	success_rate: number;
	user_facing_success_rate: number;
	user_facing_total_requests: number;
	average_latency: number;
	total_tokens: number;
	prompt_tokens: number;
	completion_tokens: number;
	total_cost: number;
	cache_hit_rate_total_requests?: number | null;
	direct_cache_hits?: number | null;
	semantic_cache_hits?: number | null;
}

// LogStatsResponse is the GET /api/logs/stats payload. The current period's
// fields stay at the top level, so this is a superset of LogStats: `previous` and
// `has_previous_period` are only populated when the caller passes
// compare_to_previous and the window is bounded.
export interface LogStatsResponse extends LogStats {
	previous?: LogStats;
	has_previous_period?: boolean;
}

export interface LogSessionDetailResponse {
	session_id: string;
	logs: LogEntry[];
	pagination: Pagination & { total_count?: number };
	count: number;
	returned_count: number;
	has_more: boolean;
}

export interface LogSessionSummaryResponse {
	session_id: string;
	count: number;
	total_cost: number;
	total_tokens: number;
	started_at?: string;
	latest_at?: string;
	duration_ms: number;
}

export interface HistogramBucket {
	timestamp: string;
	count: number;
	success: number;
	error: number;
	cancelled: number;
}

export interface LogsHistogramResponse {
	buckets: HistogramBucket[];
	bucket_size_seconds: number;
}

// Token histogram types
export interface TokenHistogramBucket {
	timestamp: string;
	prompt_tokens: number;
	completion_tokens: number;
	total_tokens: number;
	cached_read_tokens: number;
}

export interface TokenHistogramResponse {
	buckets: TokenHistogramBucket[];
	bucket_size_seconds: number;
}

// Cost histogram types
export interface CostHistogramBucket {
	timestamp: string;
	total_cost: number;
	by_model: Record<string, number>;
}

export interface CostHistogramResponse {
	buckets: CostHistogramBucket[];
	bucket_size_seconds: number;
	models: string[];
	canonical_model_names?: Record<string, string>; // model key -> canonical name from the resolved alias
}

// Model usage histogram types
export interface ModelUsageStats {
	total: number;
	success: number;
	error: number;
	cancelled: number;
}

export interface ModelHistogramBucket {
	timestamp: string;
	by_model: Record<string, ModelUsageStats>;
}

export interface ModelHistogramResponse {
	buckets: ModelHistogramBucket[];
	bucket_size_seconds: number;
	models: string[];
	canonical_model_names?: Record<string, string>; // model key -> canonical name from the resolved alias
}

// Latency histogram types
export interface LatencyHistogramBucket {
	timestamp: string;
	avg_latency: number;
	p90_latency: number;
	p95_latency: number;
	p99_latency: number;
	avg_overhead: number;
	p90_overhead: number;
	p95_overhead: number;
	p99_overhead: number;
	total_requests: number;
}

export interface LatencyHistogramResponse {
	buckets: LatencyHistogramBucket[];
	bucket_size_seconds: number;
}

// Provider-level histogram types

export interface ProviderCostHistogramBucket {
	timestamp: string;
	total_cost: number;
	by_provider: Record<string, number>;
}

export interface ProviderCostHistogramResponse {
	buckets: ProviderCostHistogramBucket[];
	bucket_size_seconds: number;
	providers: string[];
}

export interface ProviderTokenStats {
	prompt_tokens: number;
	completion_tokens: number;
	total_tokens: number;
}

export interface ProviderTokenHistogramBucket {
	timestamp: string;
	by_provider: Record<string, ProviderTokenStats>;
}

export interface ProviderTokenHistogramResponse {
	buckets: ProviderTokenHistogramBucket[];
	bucket_size_seconds: number;
	providers: string[];
}

export interface ProviderLatencyStats {
	avg_latency: number;
	p90_latency: number;
	p95_latency: number;
	p99_latency: number;
	total_requests: number;
}

export interface ProviderLatencyHistogramBucket {
	timestamp: string;
	by_provider: Record<string, ProviderLatencyStats>;
}

export interface ProviderLatencyHistogramResponse {
	buckets: ProviderLatencyHistogramBucket[];
	bucket_size_seconds: number;
	providers: string[];
}

// Throughput (tokens/sec) histogram types
// tokens_per_second is the aggregate rate for the bucket: total completion tokens
// divided by total generation latency in seconds.
export interface ThroughputHistogramBucket {
	timestamp: string;
	tokens_per_second: number;
	total_completion_tokens: number;
	total_requests: number;
}

export interface ThroughputHistogramResponse {
	buckets: ThroughputHistogramBucket[];
	bucket_size_seconds: number;
}

export interface ProviderThroughputStats {
	tokens_per_second: number;
	total_completion_tokens: number;
	total_requests: number;
}

export interface ProviderThroughputHistogramBucket {
	timestamp: string;
	by_provider: Record<string, ProviderThroughputStats>;
}

export interface ProviderThroughputHistogramResponse {
	buckets: ProviderThroughputHistogramBucket[];
	bucket_size_seconds: number;
	providers: string[];
}

export interface LogsResponse {
	logs: LogEntry[];
	pagination: Pagination;
	stats: LogStats;
}

export interface RecalculateCostResponse {
	total_matched: number;
	updated: number;
	skipped: number;
	remaining: number;
}

export interface RecalculateCostProgress {
	total_matched: number;
	processed: number;
	updated: number;
	skipped: number;
	remaining?: number;
	done: boolean;
}

// RecalcJobStatus is the status of a background cost-recalculation job, returned by
// POST /api/logs/recalculate-cost (202/409), POST /api/logs/recalculate-cost/cancel
// and GET /api/logs/recalculate-cost/status.
export interface RecalcJobStatus {
	id?: string;
	// "cancelled" is terminal like completed/failed: the job was stopped on request,
	// and the counters describe the work it committed before stopping.
	status: "idle" | "pending" | "running" | "completed" | "failed" | "cancelled";
	total: number;
	processed: number;
	updated: number;
	skipped: number;
	message?: string;
	last_error?: string;
	started_at?: string;
	updated_at?: string;
}

// Responses API types (for responses_output field)

// Message roles for responses
export type ResponsesMessageRoleType = "assistant" | "user" | "system" | "developer";

// Message types for responses
export type ResponsesMessageType =
	| "message"
	| "file_search_call"
	| "computer_call"
	| "computer_call_output"
	| "web_search_call"
	| "web_fetch_call"
	| "function_call"
	| "function_call_output"
	| "code_interpreter_call"
	| "local_shell_call"
	| "local_shell_call_output"
	| "shell_call"
	| "shell_call_output"
	| "apply_patch_call"
	| "apply_patch_call_output"
	| "video_read_call"
	| "video_read_call_output"
	| "video_metadata_call"
	| "video_metadata_call_output"
	| "reasoning_deadline"
	| "current_time_reminder"
	| "clock_call"
	| "clock_call_output"
	| "mcp_call"
	| "custom_tool_call"
	| "custom_tool_call_output"
	| "image_generation_call"
	| "mcp_list_tools"
	| "mcp_approval_request"
	| "mcp_approval_responses"
	| "reasoning"
	| "item_reference"
	| "refusal"
	| "tool_search_call"
	| "tool_search_output"
	| "additional_tools";

// Content block types for responses
export type ResponsesMessageContentBlockType =
	| "input_text"
	| "input_image"
	| "input_file"
	| "input_audio"
	| "output_text"
	| "refusal"
	| "reasoning_text";

// Content blocks for responses messages
export interface ResponsesMessageContentBlock {
	type: ResponsesMessageContentBlockType;
	file_id?: string;
	text?: string;
	image_url?: string;
	detail?: string; // "low" | "high" | "auto"
	file_data?: string; // Base64 encoded file data
	file_url?: string;
	filename?: string;
	input_audio?: {
		format: string; // "mp3" or "wav"
		data: string; // base64 encoded audio data
	};
	audio_url?: string; // flat input_audio: data URL (gpt-6.3-astra)
	format?: { type: string; sample_rate?: number }; // flat input_audio raw PCM format
	annotations?: Array<{
		type: string;
		index?: number;
		file_id?: string;
		start_index?: number;
		end_index?: number;
		filename?: string;
		title?: string;
		url?: string;
		container_id?: string;
	}>;
	logprobs?: Array<{
		bytes: number[];
		logprob: number;
		token: string;
		top_logprobs: Array<{
			bytes: number[];
			logprob: number;
			token: string;
		}>;
	}>;
	refusal?: string;
}

// Message content - can be string or array of blocks
export type ResponsesMessageContent = string | ResponsesMessageContentBlock[];

// Tool message structure
export interface ResponsesToolMessage {
	call_id?: string;
	name?: string;
	arguments?: string;
	// Tool-specific fields would be added here based on tool type
	[key: string]: any; // For tool-specific properties
}

// Reasoning content
export interface ResponsesReasoningSummary {
	type: "summary_text";
	text: string;
}

export interface ResponsesReasoning {
	summary: ResponsesReasoningSummary[];
	encrypted_content?: string;
}

// Main response message structure
export interface ResponsesMessage {
	id?: string;
	type?: ResponsesMessageType;
	status?: string; // "in_progress" | "completed" | "incomplete" | "interpreting" | "failed"
	role?: ResponsesMessageRoleType;
	content?: ResponsesMessageContent;
	// Tool message fields (merged when type indicates tool usage)
	call_id?: string;
	name?: string;
	arguments?: string;
	// Reasoning fields (merged when type is "reasoning")
	summary?: ResponsesReasoningSummary[];
	encrypted_content?: string;
	// Additional tool-specific fields
	[key: string]: any;
	output?: string | ResponsesMessageContentBlock[] | ResponsesComputerToolCallOutputData;
}

export interface ResponsesComputerToolCallOutputData {
	type: "computer_screenshot";
	file_id?: string;
	image_url?: string;
}

// Stream options for responses
export interface ResponsesStreamOptions {
	include_obfuscation?: boolean;
}

// Text configuration
export interface ResponsesTextConfig {
	format?: {
		type: "text" | "json_schema" | "json_object";
		json_schema?: {
			name: string;
			schema: Record<string, any>;
			type: string;
			description?: string;
			strict?: boolean;
		};
	};
	verbosity?: "low" | "medium" | "high";
}

// Tool choice configuration
export type ResponsesToolChoiceType =
	| "none"
	| "auto"
	| "any"
	| "required"
	| "function"
	| "allowed_tools"
	| "file_search"
	| "web_search_preview"
	| "computer_use_preview"
	| "code_interpreter"
	| "image_generation"
	| "mcp"
	| "custom";

export interface ResponsesToolChoiceStruct {
	type: ResponsesToolChoiceType;
	mode?: "none" | "auto" | "required";
	name?: string;
	server_label?: string;
	tools?: Array<{
		type: string;
		name?: string;
		server_label?: string;
	}>;
}

export type ResponsesToolChoice = string | ResponsesToolChoiceStruct;

// Tool configuration
export interface ResponsesToolFunction {
	parameters?: {
		type: string;
		description?: string;
		required?: string[];
		properties?: Record<string, unknown>;
		enum?: string[];
	};
	strict?: boolean;
}

export interface ResponsesTool {
	type: string;
	name?: string;
	description?: string;
	// Tool-specific configurations
	function?: ResponsesToolFunction;
	// Other tool type configs would be added here
	[key: string]: any;
}

// Reasoning parameters
export interface ResponsesParametersReasoning {
	effort?: "minimal" | "low" | "medium" | "high";
	/**
	 * @deprecated Use `summary` instead
	 */
	generate_summary?: string;
	summary?: "auto" | "concise" | "detailed";
}

// Response conversation structure
export type ResponsesResponseConversation = string | { id: string };

// Response instructions structure
export type ResponsesResponseInstructions = string | ResponsesMessage[];

// Response prompt structure
export interface ResponsesPrompt {
	id: string;
	variables: Record<string, any>;
	version?: string;
}

// Response usage information
export interface ResponsesResponseInputTokens {
	cached_read_tokens: number;
	cached_write_tokens: number;
}

export interface ResponsesResponseOutputTokens {
	reasoning_tokens: number;
}

export interface ResponsesExtendedResponseUsage {
	input_tokens: number;
	input_tokens_details?: ResponsesResponseInputTokens;
	output_tokens: number;
	output_tokens_details?: ResponsesResponseOutputTokens;
}

export interface ResponsesResponseUsage extends ResponsesExtendedResponseUsage {
	total_tokens: number;
}

// Response error structure
export interface ResponsesResponseError {
	code: string;
	message: string;
}

// Response incomplete details
export interface ResponsesResponseIncompleteDetails {
	reason: string;
}

// WebSocket message types
export interface WebSocketLogMessage {
	type: "log";
	operation: "create" | "update";
	payload: LogEntry;
}

// ============================================================================
// MCP Tool Log Types (separate table from LLM logs)
// ============================================================================

// MCP Tool Log Entry - represents a single MCP tool execution
export interface MCPToolLogEntry {
	request_id?: string;
	user_id?: string | null;
	user_name?: string | null;
	user_email?: string | null;
	team_id?: string | null;
	team_name?: string | null;
	customer_id?: string | null;
	customer_name?: string | null;
	business_unit_id?: string | null;
	business_unit_name?: string | null;
	// Index-aligned with their ids: team_names[i] names team_ids[i].
	team_ids?: string[];
	team_names?: string[];
	customer_ids?: string[];
	customer_names?: string[];
	business_unit_ids?: string[];
	business_unit_names?: string[];
	// Every organization record the request is attributed to, as "<entity_type>:<id>".
	entity_ids?: string[];
	budget_ids?: string[];
	rate_limit_ids?: string[];
	project_id?: string | null;
	project_name?: string | null;
	device_id?: string;
	app_key?: string;
	decision?: string;
	source?: string;
	id: string;
	llm_request_id?: string; // Links to the LLM request that triggered this tool call
	session_id?: string;
	round_trip_id?: string; // Shared by every round of one gateway tool call that asked its caller for input
	timestamp: string; // ISO string format
	tool_name: string;
	server_label?: string; // MCP server that provided the tool
	method?: string; // "prompts/get" or "resources/read" for a prompt or resource read (tool_name holds the prompt or URI); absent for a tool call
	virtual_key_id?: string;
	virtual_key_name?: string;
	arguments?: Record<string, unknown> | string; // JSON parsed tool arguments
	result?: Record<string, unknown> | string; // JSON parsed tool result
	error_details?: BifrostError;
	latency?: number; // Execution time in milliseconds
	cost?: number; // Cost in dollars (per execution cost)
	status: string; // "processing", "success", "error", or "input_required" (the server asked the caller for input)
	metadata?: Record<string, unknown>;
	plugin_logs?: string; // JSON string of plugin execution logs grouped by plugin name
	redaction_mapping?: RedactionMapping; // Present on detail responses only when the caller has Logs:Reveal
	content_withheld?: boolean; // true when the caller lacks MCPLogs:ViewContent, so arguments and results were stripped
	created_at: string; // ISO string format
	virtual_key?: VirtualKey;
	user_agent?: string; // Raw HTTP User-Agent of the calling client
	client_ip?: string; // Caller IP: leftmost X-Forwarded-For, else X-Real-IP, else the TCP peer
	app?: string; // Backend-detected client app
}

// MCP Tool Log Filters
export interface MCPToolLogFilters {
	/** IANA zone calendar periods and histogram days follow; the zone the user picked when unset. */
	timezone?: string;
	user_ids?: string[];
	team_ids?: string[];
	customer_ids?: string[];
	business_unit_ids?: string[];
	// Organization records as "<entity_type>:<id>", sent as repeated entity= params and ANDed.
	entity?: string[];
	project_ids?: string[];
	device_ids?: string[];

	tool_names?: string[];
	server_labels?: string[];
	status?: string[];
	virtual_key_ids?: string[];
	llm_request_ids?: string[];
	agent_names?: string[];
	session_id?: string;
	agent_correlation_id?: string;
	round_trip_id?: string;
	start_time?: string; // RFC3339 format
	end_time?: string; // RFC3339 format
	period?: string; // "1h","6h","24h","7d","30d","today","this_week","this_month"; resolved server-side, takes precedence over start_time/end_time
	min_latency?: number;
	max_latency?: number;
	content_search?: string;
	apps?: string[]; // Backend-detected client apps
	user_agents?: string[]; // Raw User-Agent strings; kept for backward compatibility/debug filtering
}

// MCP Tool Log Statistics
export interface MCPToolLogStats {
	total_executions: number;
	success_count: number;
	error_count: number;
	cancelled_count: number;
	/** Over finished calls, cancelled ones counted, as the LLM logs stats measure it. */
	success_rate: number;
	average_latency: number;
	total_cost: number; // Total cost in dollars
}

/** GET /api/mcp-logs/stats with compare_to_previous=true: the window's stats plus the preceding window's. */
export interface MCPToolLogStatsResponse extends MCPToolLogStats {
	previous?: MCPToolLogStats;
	has_previous_period?: boolean;
}

// MCP Tool Log Search Response
export interface MCPToolLogsResponse {
	logs: MCPToolLogEntry[];
	pagination: Pagination & { total_count: number };
	has_logs: boolean;
}

// MCP Tool Log Filter Data Response
// An id and its display name, as an MCP log filter dimension offers it.
export interface MCPToolLogFilterEntity {
	id: string;
	name: string;
}

export interface MCPToolLogFilterData {
	tool_names: string[];
	server_labels: string[];
	apps: string[];
	user_agents: string[];
	virtual_keys: VirtualKey[];
	users: MCPToolLogFilterEntity[];
	teams: MCPToolLogFilterEntity[];
	customers: MCPToolLogFilterEntity[];
	business_units: MCPToolLogFilterEntity[];
	projects: MCPToolLogFilterEntity[];
}

// WebSocket message types for MCP tool logs
export interface WebSocketMCPToolLogMessage {
	type: "mcp_log";
	operation: "create" | "update";
	payload: MCPToolLogEntry;
}

// MCP histogram types

export interface MCPHistogramBucket {
	timestamp: string;
	count: number;
	success: number;
	error: number;
	cancelled?: number;
}

export interface MCPHistogramResponse {
	buckets: MCPHistogramBucket[];
	bucket_size_seconds: number;
}

export interface MCPCostHistogramBucket {
	timestamp: string;
	total_cost: number;
}

export interface MCPCostHistogramResponse {
	buckets: MCPCostHistogramBucket[];
	bucket_size_seconds: number;
}

export interface MCPTopTool {
	tool_name: string;
	count: number;
	cost: number;
}

export interface MCPTopToolsResponse {
	tools: MCPTopTool[];
}

// Model Rankings types
export interface ModelRankingTrend {
	has_previous_period: boolean;
	requests_trend: number;
	tokens_trend: number | null;
	cost_trend: number | null;
	latency_trend: number;
	throughput_trend: number;
}

// How model rankings and the model histogram group rows: per wire model and
// provider, or merged across providers by canonical model name.
export type ModelGroupBy = "model_provider" | "model";

export interface ModelRankingEntry {
	model: string;
	canonical_model_name?: string;
	provider: string;
	// Sorted providers behind a row; set only for group_by=model, where provider is empty.
	providers?: string[];
	total_requests: number;
	success_count: number;
	success_rate: number;
	total_tokens: number;
	total_cost: number;
	avg_latency: number;
	throughput: number; // tokens/sec
	trend: ModelRankingTrend;
}

export interface ModelRankingsResponse {
	rankings: ModelRankingEntry[];
}

export interface UserRankingTrend {
	has_previous_period: boolean;
	requests_trend: number;
	tokens_trend: number | null;
	cost_trend: number | null;
}

export interface UserRankingEntry {
	user_id: string;
	total_requests: number;
	total_tokens: number;
	total_cost: number;
	trend: UserRankingTrend;
}

export interface UserRankingsResponse {
	rankings: UserRankingEntry[];
}

export type RankingDimension =
	| "team"
	| "customer"
	| "business_unit"
	| "project"
	| "user"
	| "app"
	| "user_agent"
	| "virtual_key"
	| "model_router"
	| "complexity_tier"
	// The records of one entity type, read from each request's entity_ids.
	| `entity:${string}`;

export interface DimensionRankingTrend {
	has_previous_period: boolean;
	requests_trend: number;
	tokens_trend: number | null;
	cost_trend: number | null;
}

export interface DimensionRankingEntry {
	id: string;
	name?: string;
	total_requests: number;
	total_tokens: number;
	total_cost: number;
	trend: DimensionRankingTrend;
}

export interface DimensionRankingsResponse {
	rankings: DimensionRankingEntry[];
	dimension: RankingDimension;
	total_actual_requests?: number; // shows the actual request count for units that can have multiple child entities
	total_attributed_requests?: number; // shows the request count attributed to all entities for units that can have multiple child entities
}

// Date utility functions for URL state management
export const dateUtils = {
	/**
	 * Converts a Date object to Unix timestamp (seconds)
	 */
	toUnixTimestamp: (date: Date | undefined): number | undefined => {
		if (!date) return undefined;
		return Math.floor(date.getTime() / 1000);
	},

	/**
	 * Converts Unix timestamp (seconds) to Date object
	 */
	fromUnixTimestamp: (timestamp: number | undefined): Date | undefined => {
		if (timestamp === undefined) return undefined;
		return new Date(timestamp * 1000);
	},

	/**
	 * Gets the Unix timestamp for 24 hours ago
	 */
	get24HoursAgo: (): number => {
		const date = new Date();
		date.setHours(date.getHours() - 24);
		return Math.floor(date.getTime() / 1000);
	},

	/**
	 * Gets the current Unix timestamp
	 */
	getCurrentTimestamp: (): number => {
		return Math.floor(Date.now() / 1000);
	},

	/**
	 * Converts Unix timestamp to ISO string for API calls
	 */
	toISOString: (timestamp: number | undefined): string | undefined => {
		if (timestamp === undefined) return undefined;
		return new Date(timestamp * 1000).toISOString();
	},

	/**
	 * Gets default time range (last 1 hours to now) as Unix timestamps
	 * Returns fresh timestamps on each call to avoid stale defaults
	 */
	getDefaultTimeRange: (): { startTime: number; endTime: number } => {
		const endTime = Math.floor(Date.now() / 1000);
		const date = new Date();
		date.setHours(date.getHours() - 1);
		const startTime = Math.floor(date.getTime() / 1000);
		return { startTime, endTime };
	},
};