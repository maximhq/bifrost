import { BaseProvider, ConcurrencyAndBufferSize, KnownProvider, NetworkConfig, ServiceTier } from "@/lib/types/config";
import { ProviderName } from "./logs";

/**
 * Parse a trial expiry string with strict validation.
 * Accepts either a bare date (YYYY-MM-DD) or a full RFC3339 timestamp
 * (YYYY-MM-DDTHH:mm:ssZ) — the Docker build injects the latter, since the Go
 * side needs an RFC3339 value. Only the calendar date is significant for the
 * banner, so any time component is ignored and the date is taken at local
 * midnight. Returns null if the string is empty, malformed, or represents an
 * invalid date.
 */
function parseTrialExpiry(dateStr: string | undefined): Date | null {
	if (!dateStr || !dateStr.trim()) return null;

	// Accept YYYY-MM-DD optionally followed by a time component (e.g. the
	// RFC3339 "T00:00:00Z" suffix), and capture just the date part.
	const dateRegex = /^(\d{4})-(\d{2})-(\d{2})(?:[T ].*)?$/;
	const match = dateRegex.exec(dateStr.trim());
	if (!match) return null;

	const [, yearStr, monthStr, dayStr] = match;
	const year = Number(yearStr);
	const month = Number(monthStr);
	const day = Number(dayStr);
	const date = new Date(year, month - 1, day);

	// Validate the date components match (catches invalid dates like 2024-02-30)
	if (date.getFullYear() !== year || date.getMonth() !== month - 1 || date.getDate() !== day) {
		return null;
	}

	return date;
}

// Model placeholders based on provider type
export const ModelPlaceholders = {
	default: "e.g. gpt-4, gpt-3.5-turbo. Leave blank for all models.",
	anthropic: "e.g. claude-3-haiku, claude-2.1",
	azure: "e.g. gpt-4, gpt-35-turbo (must match alias keys)",
	bedrock: "e.g. claude-v2, titan-text-express-v1, ai21-j2-mid",
	bedrock_mantle: "e.g. anthropic.claude-opus-4-8, openai.gpt-oss-120b",
	sagemaker: "e.g. my-qwen-endpoint, us-west-2/my-endpoint/my-inference-component",
	cerebras: "e.g. cerebras-2, cerebras-2-vision",
	cohere: "e.g. command-r, command-r-plus",
	deepseek: "e.g. deepseek-v4-flash, deepseek-v4-pro",
	gemini: "e.g. gemini-1.5-pro, gemini-1.5-flash",
	groq: "e.g. llama3-70b-8192, mixtral-8x7b-32768",
	huggingface: "e.g. sambanova/meta-llama/Llama-3.1-8B-Instruct, nebius/Qwen/Qwen3-Embedding-8B",
	mistral: "e.g. mistral-7b-instruct, mixtral-8x7b",
	openrouter: "e.g. openai/gpt-4, anthropic/claude-3-haiku",
	sgl: "e.g. sgl-2, sgl-vision",
	parasail: "e.g. parasail-2, parasail-vision",
	elevenlabs: "e.g. eleven_multilingual_v2, eleven_turbo_v2",
	perplexity: "e.g. sonar-pro, sonar-deep-research",
	ollama: "e.g. llama3.1, llama2",
	"opencode-go": "e.g. gpt-5.5, claude-sonnet-4-6",
	"opencode-zen": "e.g. gpt-5.5, claude-sonnet-4-6",
	openai: "e.g. gpt-4, gpt-4o, gpt-4o-mini, gpt-3.5-turbo",
	vertex: "e.g. gemini-1.5-pro, text-bison, chat-bison",
	nebius: "e.g. openai/gpt-oss-120b, google/gemma-2-9b-it-fast, Qwen/Qwen2.5-VL-72B-Instruct",
	xai: "e.g. grok-4-0709, grok-3-mini, grok-3, grok-2-vision-1212",
	replicate: "e.g. meta/llama3-1-8b-instruct, black-forest-labs/flux-dev",
	vllm: "e.g. Qwen/Qwen3-0.6B, Qwen/Qwen3-1.5B",
	runway: "e.g. gen4_turbo_image_to_video, gen3a_turbo_image_to_video",
	runware: "e.g. runware:100@1, runware:101@1",
	fireworks: "e.g. accounts/fireworks/models/deepseek-v3p2",
	sarvam: "e.g. sarvam-105b, glm5.3-flash, gemma4",
	wafer: "e.g. glm-5.2, kimi-k2.6",
	minimax: "e.g. MiniMax-M3, image-01, MiniMax-H3",
	byteplus: "e.g. deepseek-v4-flash-260425, dola-seedream-5-0-pro-260628, dreamina-seedance-2-5-260628",
	machgen: "e.g. MiniMax-H3, Kling-v3, FLUX.2-dev",
	baseten: "e.g. zai-org/GLM-5.3, openai/gpt-oss-120b",
	kimchi: "e.g. deepseek-v4.1-flash, glm-5.3-flash, minimax-m3",
	alchemy: "e.g. zai-org/GLM-5.3, moonshotai/Kimi-K3.1-Pro, deepseek-ai/DeepSeek-V4.1-Flash-1017",
	databricks: "e.g. databricks-claude-sonnet-4-5, system.ai.claude-sonnet-4-5",
	cloudflare: "e.g. @cf/meta/llama-4-scout-17b-16e-instruct, @cf/baai/bge-large-en-v1.5",
	"github-copilot": "e.g. gpt-5.5, claude-sonnet-4-6",
	typesafe: "e.g. jev-1.13.0, jev-latest, jev-preview",
	soniox: "e.g. stt-async-v6, stt-rt-v6, tts-rt-v2",
	coreweave_forge: "e.g. meta-llama/Llama-3.3-70B-Instruct",
	uncensoredlabs: "e.g. deepseek-v4.1-flash-1214-abliterated, kimi-k3.1-pro-abliterated",
};

export const isKeyRequiredByProvider: Record<ProviderName, boolean> = {
	anthropic: true,
	azure: true,
	bedrock: true,
	bedrock_mantle: true,
	sagemaker: true,
	cerebras: true,
	cohere: true,
	deepseek: true,
	gemini: true,
	groq: true,
	huggingface: true,
	mistral: true,
	openrouter: true,
	sgl: false,
	parasail: true,
	elevenlabs: true,
	ollama: false,
	"opencode-go": true,
	"opencode-zen": true,
	openai: true,
	vertex: true,
	perplexity: true,
	nebius: true,
	xai: true,
	replicate: true,
	runway: true,
	runware: true,
	vllm: false,
	fireworks: true,
	sarvam: true,
	wafer: true,
	minimax: true,
	byteplus: true,
	machgen: true,
	baseten: true,
	kimchi: true,
	alchemy: true,
	databricks: false,
	cloudflare: true,
	"github-copilot": true,
	typesafe: true,
	soniox: true,
	coreweave_forge: true,
	uncensoredlabs: true,
};

export const DefaultNetworkConfig = {
	base_url: "",
	default_request_timeout_in_seconds: 300,
	max_retries: 0,
	retry_backoff_initial: 1000,
	retry_backoff_max: 10000,
	insecure_skip_verify: false,
	ca_cert_pem: { value: "", ref: "" },
	stream_idle_timeout_in_seconds: 120,
	keep_alive_timeout_in_seconds: 30,
	max_conns_per_host: 5000,
	enforce_http2: false,
	http2_ping_interval_in_seconds: 0,
	allow_private_network: false,
} satisfies NetworkConfig;

export const DefaultPerformanceConfig = {
	concurrency: 1000,
	buffer_size: 5000,
} satisfies ConcurrencyAndBufferSize;

// Each entry sets its own border to match its family; without it the badge
// falls back to the default variant's border-primary (green), which clashes
// on the red/amber/blue states.
export const MCP_STATUS_COLORS: Record<string, string> = {
	healthy: "border-chart-success/30 bg-chart-success/10 text-chart-success-ink",
	error: "border-chart-error/30 bg-chart-error/10 text-chart-error-ink",
	// Amber, not red/gray: Bifrost's own connection check most recently
	// failed, but this is purely informational — nothing is gated on it, and
	// it self-heals on the next successful check. Same mild treatment as
	// pending_verification, deliberately distinct from needs_reauth's red
	// ("action required").
	unstable: "bg-yellow-100 text-yellow-800 border-yellow-200 dark:border-yellow-800/40 dark:bg-yellow-950/40 dark:text-yellow-300",
	pending_verification:
		"bg-yellow-100 text-yellow-800 border-yellow-200 dark:border-yellow-800/40 dark:bg-yellow-950/40 dark:text-yellow-300",
	disabled: "bg-orange-100 text-orange-800 border-orange-200 dark:border-orange-800/40 dark:bg-orange-950/40 dark:text-orange-300",
	// Same red as `error`: the client's credential has died and it can't be
	// used until a human reauthorizes it, mirroring the "destructive" treatment
	// this status already gets on the MCP sessions table.
	needs_reauth: "border-chart-error/30 bg-chart-error/10 text-chart-error-ink",
	// Distinct blue/purple, not amber/red: unlike unstable, this isn't "one
	// instance's check currently failing" — it's "instances disagree with
	// each other about the state," which needs its own visual signal to
	// prompt a look at the per-instance breakdown rather than being read as
	// just another flavor of unhealthy.
	degraded: "bg-blue-100 text-blue-800 border-blue-200 dark:border-blue-800/40 dark:bg-blue-950/40 dark:text-blue-300",
};

// Credential row statuses (the admin/shared OAuth token or the admin header
// values a server holds on its own behalf), in the same soft-pill palette as
// MCP_STATUS_COLORS so a credential badge reads like every other status
// badge: green for usable, red for "a human must act", amber for
// informational.
export const MCP_CREDENTIAL_STATUS_COLORS: Record<string, string> = {
	active: "border-chart-success/30 bg-chart-success/10 text-chart-success-ink",
	needs_reauth: "border-chart-error/30 bg-chart-error/10 text-chart-error-ink",
	needs_update: "border-chart-error/30 bg-chart-error/10 text-chart-error-ink",
	orphaned: "bg-yellow-100 text-yellow-800 border-yellow-200 dark:border-yellow-800/40 dark:bg-yellow-950/40 dark:text-yellow-300",
	// Sessions table only: an OAuth flow that was started but not completed.
	pending: "bg-gray-100 text-gray-800 border-gray-200 dark:border-border dark:bg-muted dark:text-muted-foreground",
	// Fallback for a status value this build does not know. Neutral on
	// purpose: an unrecognized status must not read as usable.
	unknown: "bg-gray-100 text-gray-800 border-gray-200 dark:border-border dark:bg-muted dark:text-muted-foreground",
};

// Service tiers a key or alias may set, by base provider; mirrors keyServiceTiers in core/schemas/account.go.
// A provider not listed takes no key tier, so the setting is hidden for it.
export const PROVIDER_SERVICE_TIERS: Partial<Record<KnownProvider, ServiceTier[]>> = {
	openai: ["auto", "default", "flex", "priority", "fast", "ultrafast"],
	azure: ["auto", "default", "flex", "priority"],
	anthropic: ["auto", "default"],
	vertex: ["default", "flex", "priority"],
	gemini: ["default", "flex", "priority"],
};

// Mapping of what IS supported by each base provider
export const PROVIDER_SUPPORTED_REQUESTS: Record<BaseProvider, string[]> = {
	openai: [
		"list_models",
		"model_retrieve",
		"text_completion",
		"text_completion_stream",
		"chat_completion",
		"chat_completion_stream",
		"responses",
		"responses_stream",
		"responses_retrieve",
		"responses_delete",
		"responses_cancel",
		"responses_input_items",
		"embedding",
		"speech",
		"speech_stream",
		"transcription",
		"transcription_stream",
		"image_generation",
		"image_generation_stream",
		"image_edit",
		"image_edit_stream",
		"image_variation",
		"count_tokens",
		"decisions",
		"video_generation",
		"video_edit",
		"video_retrieve",
		"video_download",
		"video_delete",
		"video_list",
		"video_remix",
		"live",
		"passthrough",
		"passthrough_stream",
	],
	anthropic: [
		"list_models",
		"model_retrieve",
		"chat_completion",
		"chat_completion_stream",
		"responses",
		"responses_stream",
		"count_tokens",
		"passthrough",
		"passthrough_stream",
	],
	gemini: [
		"list_models",
		"model_retrieve",
		"chat_completion",
		"chat_completion_stream",
		"responses",
		"responses_stream",
		"embedding",
		"transcription",
		"transcription_stream",
		"speech",
		"speech_stream",
		"image_generation",
		"image_edit",
		"count_tokens",
		"video_generation",
		"video_retrieve",
		"video_download",
		"video_delete",
		"video_list",
		"video_remix",
		"passthrough",
		"passthrough_stream",
	],
	cohere: [
		"list_models",
		"model_retrieve",
		"chat_completion",
		"chat_completion_stream",
		"responses",
		"responses_stream",
		"embedding",
		"count_tokens",
	],
	bedrock: [
		"list_models",
		"text_completion",
		"chat_completion",
		"chat_completion_stream",
		"responses",
		"responses_stream",
		"embedding",
		"image_generation",
		"image_edit",
		"image_variation",
	],
	replicate: [
		"list_models",
		"text_completion",
		"chat_completion",
		"chat_completion_stream",
		"responses",
		"responses_stream",
		"image_generation",
		"image_generation_stream",
		"image_edit",
		"image_edit_stream",
		"video_generation",
		"video_retrieve",
		"video_download",
		"video_delete",
		"video_list",
		"video_remix",
	],
	fireworks: [
		"list_models",
		"text_completion",
		"text_completion_stream",
		"chat_completion",
		"chat_completion_stream",
		"responses",
		"responses_stream",
		"embedding",
	],
	typesafe: ["list_models", "decisions"],
};

export const IS_ENTERPRISE = process.env.BIFROST_IS_ENTERPRISE === "true";
export const TRIAL_EXPIRY = parseTrialExpiry(process.env.BIFROST_ENTERPRISE_TRIAL_EXPIRY);