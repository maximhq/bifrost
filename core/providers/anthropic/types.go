package anthropic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Since Anthropic always needs to have a max_tokens parameter, we set a default value if not provided.
const (
	AnthropicDefaultMaxTokens = 4096
	MinimumReasoningMaxTokens = 1024

	// AnthropicBetaHeader is the HTTP header name used to enable Anthropic beta features.
	AnthropicBetaHeader = "anthropic-beta"
	// AnthropicDangerousToolUseBetaHeader activates safeguards evaluation.
	AnthropicDangerousToolUseBetaHeader       = "dangerous-tool-use-2026-09-03"
	AnthropicDangerousToolUseBetaHeaderPrefix = "dangerous-tool-use-"
	// AnthropicAutoModeClassifierBetaHeaderPrefix rides on Claude Code's auto-mode
	// classifier follow-up requests; sibling of dangerous-tool-use, same feature gate.
	AnthropicAutoModeClassifierBetaHeaderPrefix = "auto-mode-classifier-"

	// Beta headers for various Anthropic features
	// AnthropicFilesAPIBetaHeader is the required beta header for the Files API.
	AnthropicFilesAPIBetaHeader = "files-api-2025-04-14"
	// AnthropicOAuthBetaHeader must accompany every request authenticated with an OAuth bearer.
	AnthropicOAuthBetaHeader = "oauth-2025-04-20"
	// AnthropicStructuredOutputsBetaHeader is required for strict tool validation and output_format.
	AnthropicStructuredOutputsBetaHeader = "structured-outputs-2025-11-13"
	// AnthropicAdvancedToolUseBetaHeader now gates only allowed_callers (programmatic
	// tool calling) — see AnthropicToolSearchBetaHeader below for defer_loading, which
	// used to be part of this bundle but is gated by its own beta as of current docs.
	// https://platform.claude.com/docs/en/build-with-claude/overview ("Programmatic tool calling" row)
	AnthropicAdvancedToolUseBetaHeader = "advanced-tool-use-2025-11-20"
	// AnthropicToolSearchBetaHeader is required for tool.defer_loading and the
	// tool_search_tool_* server tool. Available on the Claude API, Vertex AI,
	// Azure AI Foundry, and Claude in Amazon Bedrock (Mantle) — but NOT on classic
	// Amazon Bedrock's Converse API, which Bifrost's Bedrock provider always uses
	// for tool-bearing requests. AWS's own docs restrict this feature to the
	// InvokeModel/InvokeModelWithResponseStream APIs, never Converse:
	// https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages-tool-use.html
	// https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool
	// Do not gate this on AdvancedToolUse, and do not add a bundle fallback for Bedrock.
	AnthropicToolSearchBetaHeader = "tool-search-tool-2025-10-19"
	// AnthropicToolExamplesBetaHeader is required for tool.input_examples as a
	// standalone feature (Bedrock supports this narrow header without the full
	// advanced-tool-use-2025-11-20 bundle).
	// Source: AWS Bedrock user guide beta-header list:
	// https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages.html
	AnthropicToolExamplesBetaHeader = "tool-examples-2025-10-29"
	// AnthropicMCPClientBetaHeader is required for MCP servers (current version).
	AnthropicMCPClientBetaHeader = "mcp-client-2025-11-20"
	// AnthropicMCPClientBetaHeaderDeprecated is the previous MCP beta header (kept for fallback).
	AnthropicMCPClientBetaHeaderDeprecated = "mcp-client-2025-04-04"
	// AnthropicMCPClientInlineToolsBetaHeader is required for an mcp_toolset defined by value in a tool_addition block.
	AnthropicMCPClientInlineToolsBetaHeader = "mcp-client-2026-09-15"
	// AnthropicPromptCachingScopeBetaHeader is required for prompt caching scope.
	AnthropicPromptCachingScopeBetaHeader = "prompt-caching-scope-2026-01-05"
	// AnthropicCompactionBetaHeader is required for compaction.
	AnthropicCompactionBetaHeader = "compact-2026-01-12"
	// AnthropicContextManagementBetaHeader is required for context management.
	AnthropicContextManagementBetaHeader = "context-management-2025-06-27"
	// AnthropicInterleavedThinkingBetaHeader is required for interleaved thinking between tool calls.
	// Deprecated on Opus 4.6/Sonnet 4.6 (use adaptive thinking); active on older Claude 4 models.
	AnthropicInterleavedThinkingBetaHeader = "interleaved-thinking-2025-05-14"
	// AnthropicSkillsBetaHeader is required for Agent Skills (also requires code-execution + files-api headers).
	AnthropicSkillsBetaHeader = "skills-2025-10-02"
	// AnthropicContext1MBetaHeader is required for 1M context window on Sonnet 4.5 and Sonnet 4.
	// GA on Opus 4.6 and Sonnet 4.6 (no header needed).
	AnthropicContext1MBetaHeader = "context-1m-2025-08-07"
	// AnthropicFastModeBetaHeader is required for fast mode on Opus 4.6 (research preview).
	AnthropicFastModeBetaHeader = "fast-mode-2026-02-01"
	// AnthropicRedactThinkingBetaHeader is required for redacting thinking blocks in responses.
	AnthropicRedactThinkingBetaHeader = "redact-thinking-2026-02-12"
	// AnthropicTaskBudgetsBetaHeader is required for output_config.task_budget (Opus 4.7+).
	AnthropicTaskBudgetsBetaHeader = "task-budgets-2026-03-13"
	// AnthropicAdvisorBetaHeader is required for the advisor_20260301 server tool. Anthropic API only.
	AnthropicAdvisorBetaHeader = "advisor-tool-2026-03-01"
	// AnthropicCacheDiagnosisBetaHeader is required for cache diagnostics (diagnostics.previous_message_id). Anthropic API only.
	AnthropicCacheDiagnosisBetaHeader = "cache-diagnosis-2026-04-07"
	// AnthropicEagerInputStreamingBetaHeader is required for eager_input_streaming
	// on custom tools (streams input_json_delta before full args are determined).
	// Per Table 20: GA on Anthropic/Bedrock/Vertex, Beta on Azure.
	AnthropicEagerInputStreamingBetaHeader = "fine-grained-tool-streaming-2025-05-14"
	// AnthropicServerSideFallbackBetaHeader is required for the native "fallbacks"
	// request field (server-side refusal fallback). Anthropic API only.
	AnthropicServerSideFallbackBetaHeader = "server-side-fallback-2026-06-01"
	// AnthropicServerSideFallbackDefaultBetaHeader is the superset header required for
	// the fallbacks:"default" form (Opus 5 default fallback routing); it also accepts
	// the explicit-list form. Shares the server-side-fallback- prefix for dedup/filter.
	AnthropicServerSideFallbackDefaultBetaHeader = "server-side-fallback-2026-07-01"
	// AnthropicFallbackCreditBetaHeader is required to receive fallback_credit_token
	// on a refusal and to redeem it on the retry. Unlike server-side fallback this is
	// supported on every Anthropic-family surface, under the same date.
	AnthropicFallbackCreditBetaHeader = "fallback-credit-2026-06-01"
	// AnthropicMidConversationToolChangesBetaHeader enables tool_addition / tool_removal
	// blocks inside mid_conv_system messages, so tools can be offered/withdrawn mid-turn
	// while the tools array (and the cached prefix) stays fixed. Native Anthropic surface
	// (Claude API direct + Claude in Amazon Bedrock via Mantle); Bedrock is Opus 5 only.
	AnthropicMidConversationToolChangesBetaHeader = "mid-conversation-tool-changes-2026-07-01"
	// AnthropicInlineToolsBetaHeader lets a tool_addition block carry the tool by value
	// ({type: tool_definition, definition: {...}}). It also enables the by-reference blocks,
	// so it can be sent alone. Claude API direct (+ Bedrock Mantle, which forwards the body).
	AnthropicInlineToolsBetaHeader = "inline-tools-2026-09-15"
	// AnthropicMidConversationOutputConfigBetaHeader enables output_config.effort on a
	// role:"system" message inside messages (per-message effort), so the effort level can
	// change from that point on without invalidating the cached prefix. Claude API direct;
	// Fable/Mythos, Opus 5+, Sonnet 5.5. Other models 400 on the field.
	AnthropicMidConversationOutputConfigBetaHeader = "mid-conversation-output-config-2026-07-01"
	// AnthropicThinkingDisplayUpdatesBetaHeader gates thinking.display:"updates": reasoning blocks
	// come back empty (as with "omitted") while the short progress updates written between tool
	// calls come back as text. Without it the value is rejected like an unknown display value.
	AnthropicThinkingDisplayUpdatesBetaHeader = "thinking-display-updates-2026-08-18"
	// AnthropicThinkingDisplayUpdates is the thinking.display value that needs that beta.
	AnthropicThinkingDisplayUpdates = "updates"
	// AnthropicThinkingBindingControlsBetaHeader gates thinking.block_binding (and the
	// response's input_transformations). Without it the field is a 400.
	AnthropicThinkingBindingControlsBetaHeader = "thinking-binding-controls-2026-08-01"

	// AnthropicComputerUseBetaHeader is required for computer use (version-specific).
	// computer_20251124 (Opus 4.6, Sonnet 4.6, Opus 4.5) uses the newer beta header.
	AnthropicComputerUseBetaHeader20251124 = "computer-use-2025-11-24"
	// computer_20250124 (all other supported models) uses the older beta header.
	AnthropicComputerUseBetaHeader20250124 = "computer-use-2025-01-24"

	// Prefixes for beta headers (version-bump proof).
	// Use these with strings.HasPrefix when filtering headers per provider,
	// so that future date bumps (e.g. structured-outputs-2025-12-15) are still matched.
	AnthropicAdvancedToolUseBetaHeaderPrefix     = "advanced-tool-use-"
	AnthropicToolSearchBetaHeaderPrefix          = "tool-search-tool-"
	AnthropicToolExamplesBetaHeaderPrefix        = "tool-examples-"
	AnthropicStructuredOutputsBetaHeaderPrefix   = "structured-outputs-"
	AnthropicPromptCachingScopeBetaHeaderPrefix  = "prompt-caching-scope-"
	AnthropicMCPClientBetaHeaderPrefix           = "mcp-client-"
	AnthropicInterleavedThinkingBetaHeaderPrefix = "interleaved-thinking-"
	AnthropicSkillsBetaHeaderPrefix              = "skills-"
	AnthropicContext1MBetaHeaderPrefix           = "context-1m-"
	AnthropicFastModeBetaHeaderPrefix            = "fast-mode-"
	AnthropicCacheDiagnosisBetaHeaderPrefix      = "cache-diagnosis-"
	AnthropicRedactThinkingBetaHeaderPrefix      = "redact-thinking-"
	AnthropicTaskBudgetsBetaHeaderPrefix         = "task-budgets-"
	AnthropicEagerInputStreamingBetaHeaderPrefix = "fine-grained-tool-streaming-"
	AnthropicContextManagementBetaHeaderPrefix   = "context-management-"
	AnthropicCompactionBetaHeaderPrefix          = "compact-"
	AnthropicAdvisorBetaHeaderPrefix             = "advisor-tool-"
	AnthropicServerSideFallbackBetaHeaderPrefix  = "server-side-fallback-"
	AnthropicFallbackCreditBetaHeaderPrefix      = "fallback-credit-"
	// Mid-conversation tool changes (Opus 5).
	AnthropicMidConversationToolChangesBetaHeaderPrefix  = "mid-conversation-tool-changes-"
	AnthropicMidConversationOutputConfigBetaHeaderPrefix = "mid-conversation-output-config-"
	AnthropicInlineToolsBetaHeaderPrefix                 = "inline-tools-"
	AnthropicThinkingDisplayUpdatesBetaHeaderPrefix      = "thinking-display-updates-"
	AnthropicThinkingBindingControlsBetaHeaderPrefix     = "thinking-binding-controls-"
)

// ProviderFeatureSupport defines which Anthropic features a given provider supports.
//
// Authoritative sources (verified 2026-04-17):
//
//	A  = Anthropic feature-availability table:
//	     https://platform.claude.com/docs/en/build-with-claude/overview
//	B-compact = AWS Bedrock compaction page ("Compaction is currently not
//	     supported by the Converse API, however it is supported with InvokeModel"):
//	     https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-compaction.html
//	TS-bedrock = tool search on Bedrock is InvokeModel-only ("On Amazon Bedrock,
//	     server-side tool search is available only through the InvokeModel API,
//	     not the Converse API"):
//	     https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool
//	B-header = AWS Bedrock user guide beta-header list:
//	     https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages.html
//	B-platform = https://platform.claude.com/docs/en/build-with-claude/claude-on-amazon-bedrock
//	V-platform = https://platform.claude.com/docs/en/build-with-claude/claude-on-vertex-ai
//	V-fast = Claude fast mode on Vertex AI (supported models, locations, no beta header):
//	     https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/partner-models/claude/fast-mode
//	Az-platform = https://platform.claude.com/docs/en/build-with-claude/claude-in-microsoft-foundry
//	MCP-excl = MCP connector explicit Bedrock/Vertex exclusion:
//	     https://platform.claude.com/docs/en/agents-and-tools/mcp-connector
//	Advisor-excl = Advisor tool Claude-API-only:
//	     https://platform.claude.com/docs/en/agents-and-tools/tool-use/advisor-tool
//	SO-mantle-excl = Structured outputs unsupported on the bedrock-mantle
//	     Messages API, per the "Supported APIs or features" table:
//	     https://docs.aws.amazon.com/bedrock/latest/userguide/structured-output.html
type ProviderFeatureSupport struct {
	WebSearch              bool // web_search server tool (cite: A)
	WebSearchNova          bool // web_search via nova_grounding — Bedrock Responses path only, not Chat/Converse
	WebSearchDynamic       bool // web_search_20260209 dynamic filtering (cite: A)
	WebFetch               bool // web_fetch server tool (cite: A)
	CodeExecution          bool // code_execution server tool (cite: A)
	CodeExecNova           bool // code_execution via nova_code_interpreter — Bedrock Responses path only, not Chat/Converse
	ComputerUse            bool // computer_use client tool (cite: A, B-header)
	Bash                   bool // bash client tool (cite: A, B-header)
	Memory                 bool // memory client tool — on Bedrock bundled under context-management-2025-06-27 (cite: A, B-header)
	TextEditor             bool // text_editor client tool (cite: A)
	ToolSearch             bool // tool_search server tool + tool.defer_loading — tool-search-tool-2025-10-19 (cite: A). On classic Amazon Bedrock AWS restricts this to InvokeModel/InvokeModelWithResponseStream, never Converse (cite: TS-bedrock); the Bedrock provider routes any request carrying a tool_search tool or defer_loading to InvokeModel (bedrock.go, InvokeModel section), so the flag is on.
	ToolSearchHeaderless   bool // tool search served without (and rejecting) the tool-search-tool-* beta header
	MCP                    bool // MCP connector — explicit "not supported on Bedrock/Vertex" (cite: MCP-excl)
	AdvancedToolUse        bool // advanced-tool-use-2025-11-20 bundle: allowed_callers only as of current docs — defer_loading now has its own beta, see ToolSearch (cite: A)
	InputExamples          bool // tool.input_examples standalone — tool-examples-2025-10-29. Bedrock supports this independently of the AdvancedToolUse bundle (cite: B-header). On Anthropic / Azure the bundle implicitly covers it.
	StructuredOutputs      bool // strict tool validation / output_format (cite: A)
	PromptCachingScope     bool // cache_control.scope — prompt-caching-scope-2026-01-05 (cite: A)
	Compaction             bool // compact_20260112 (cite: A, B-header)
	ContextEditing         bool // clear_tool_uses / clear_thinking (cite: A, B-header)
	ContextManagementField bool // provider accepts the context_management JSON body field at all; false → entire field dropped regardless of edit types
	FilesAPI               bool // files-api-2025-04-14, file_id source (cite: A)
	InterleavedThinking    bool // interleaved thinking between tool calls (cite: A, B-header; fails on non-allowlisted models on Bedrock/Vertex)
	Skills                 bool // Agent Skills — container.skills object (cite: A)
	ContainerBasic         bool // Bare string-form container id — universally supported (cite: A)
	Context1M              bool // 1M context window — context-1m-2025-08-07 (cite: A)
	FastMode               bool // Opus 4.6 research preview — fast-mode-2026-02-01 (cite: A)
	FastModeHeaderless     bool // speed:"fast" served without the fast-mode-* beta header (Vertex); the header is never added and is stripped if a client sends it
	RedactThinking         bool // redact-thinking-2026-02-12 (cite: A) — note Bedrock has its own "thinking encryption" (different mechanism)
	TaskBudgets            bool // output_config.task_budget — task-budgets-2026-03-13 (cite: A)
	InferenceGeo           bool // inference_geo field — Claude API only; Bedrock/Vertex/Azure use their own region-routing mechanisms (cite: A)
	EagerInputStreaming    bool // fine-grained-tool-streaming-2025-05-14 (cite: A, B-header)
	AdvisorTool            bool // advisor_tool_result block — Anthropic only (cite: Advisor-excl)
	FileSearch             bool // file_search server tool (OpenAI-only)
	ImageGeneration        bool // image_generation server tool (OpenAI-only)
	ServiceTier            bool // service_tier request field — strip when false (Vertex uses headers instead)
	Diagnostics            bool // diagnostics request field — cache diagnostics (cache-diagnosis-2026-04-07 beta, diagnostics.previous_message_id). Claude API only per docs ("not supported on Amazon Bedrock or Vertex AI"); stripped elsewhere fail-closed. Azure rejects it.
	ServerSideFallback     bool // native "fallbacks" request field — server-side-fallback-2026-06-01. Claude API only per docs ("not available on Amazon Bedrock, Google Cloud, or Microsoft Foundry").
	FallbackCredit         bool // fallback_credit_token request field + stop_details credit fields — fallback-credit-2026-06-01. Documented on the Claude API, Amazon Bedrock, Google Cloud and Microsoft Foundry, i.e. the inverse of ServerSideFallback.
	Safeguards             bool // Opaque Claude auto-mode classifier payloads; supported models require the dangerous-tool-use beta.
	MidConvToolChanges     bool // tool_addition/tool_removal blocks — mid-conversation-tool-changes-2026-07-01 (+ inline-tools-2026-09-15). Model gate enforced upstream; Bedrock carries them on InvokeModel only.
	MidConvOutputConfig    bool // per-message output_config.effort on role:"system" messages — mid-conversation-output-config-2026-07-01. Model-gated by DefaultSupportsMidConversationOutputConfig; Bedrock carries it on InvokeModel only.
	ThinkingDisplayUpdates bool // thinking.display:"updates" — thinking-display-updates-2026-08-18. Surface-level; SupportsThinkingDisplayUpdates adds the per-model gate.
	ThinkingBinding        bool // thinking.block_binding — thinking-binding-controls-2026-08-01. Claude API, Foundry, Vertex, Bedrock and Bedrock Mantle (verified); stripped elsewhere.
}

// ProviderFeatures maps each provider to its supported Anthropic features.
//
// Every cell below is sourced from the docs named in ProviderFeatureSupport.
// "Not documented" in upstream docs is treated as unsupported here; if a user
// needs a pass-through, ExtraParams still works.
var ProviderFeatures = map[schemas.ModelProvider]ProviderFeatureSupport{
	// Anthropic Claude API direct (cite: A across the board).
	schemas.Anthropic: {
		WebSearch: true, WebSearchDynamic: true, WebFetch: true, CodeExecution: true,
		ComputerUse: true, Bash: true, Memory: true, TextEditor: true, ToolSearch: true,
		MCP: true, AdvancedToolUse: true, InputExamples: true, StructuredOutputs: true, PromptCachingScope: true,
		Compaction: true, ContextEditing: true, ContextManagementField: true, FilesAPI: true,
		InterleavedThinking: true, Skills: true, ContainerBasic: true, Context1M: true,
		FastMode: true, RedactThinking: true, TaskBudgets: true,
		InferenceGeo: true, EagerInputStreaming: true, AdvisorTool: true,
		ServiceTier:         true,
		Diagnostics:         true, // cache-diagnosis-2026-04-07 — Claude API only; only this provider keeps diagnostics.previous_message_id.
		ServerSideFallback:  true, // server-side-fallback-2026-06-01 — Claude API only.
		FallbackCredit:      true, // fallback-credit-2026-06-01.
		Safeguards:          true, // Claude Code auto-mode classifier; model-gated with the required beta.
		MidConvToolChanges:  true, // mid-conversation-tool-changes-2026-07-01.
		MidConvOutputConfig: true, // mid-conversation-output-config-2026-07-01.

		ThinkingDisplayUpdates: true, // thinking-display-updates-2026-08-18.
		ThinkingBinding:        true, // thinking-binding-controls-2026-08-01.
	},
	// Google Vertex AI — cite: A (overview table) and V-platform.
	// Notably NOT supported: MCP (MCP-excl), Skills/container.skills,
	// InferenceGeo, TaskBudgets, AdvisorTool, StructuredOutputs,
	// PromptCachingScope (per A overview "Automatic prompt caching" row =
	//     claudeApi + azureAiBeta only; not yet rolled out to Vertex),
	// FilesAPI, WebFetch, CodeExecution, AdvancedToolUse, RedactThinking.
	//
	// Context editing (context-management-2025-06-27 beta header) and the
	// context_management body field ARE supported on Vertex (Beta). Cite:
	// https://platform.claude.com/docs/en/build-with-claude/overview
	// → "Context management" → Context editing row marked
	// `<PlatformAvailability claudeApiBeta bedrockBeta vertexAiBeta azureAiBeta />`.
	// Re-enabled 2026-05-01; PR #3055 had disabled this after a transient 400,
	// which the documented availability supersedes.
	//
	// Compaction is also documented on Vertex per the same overview table
	// (compact-2026-01-12 beta header).
	schemas.Vertex: {
		WebSearch:   true, // web search GA on Vertex per A; earlier code restricted to web_search_20250305 — A doesn't qualify
		ComputerUse: true, Bash: true, Memory: true, TextEditor: true, ToolSearch: true,
		ContainerBasic:         true,
		Compaction:             true,
		ContextEditing:         true, // context-management-2025-06-27 supported on Vertex (Beta) — see comment above
		ContextManagementField: true, // Vertex accepts the context_management body field
		InterleavedThinking:    true, // V-platform confirms; fails on non-allowlisted 4-series
		Context1M:              true,
		EagerInputStreaming:    true, // fine-grained-tool-streaming GA per A
		FallbackCredit:         true, // fallback credit is documented on Google Cloud
		ThinkingDisplayUpdates: true, // thinking-display-updates-2026-08-18 — accepted on Vertex (verified live with the beta forwarded; without it display:"updates" 400s).
		FastMode:               true, // speed:"fast" GA on Vertex for the models DefaultSupportsFastMode lists (Fable 5.2); global/us/eu locations only, Vertex 400s elsewhere (cite: V-fast)
		FastModeHeaderless:     true, // V-fast: "No anthropic-beta header is required"
		MidConvToolChanges:     true, // mid-conversation-tool-changes-2026-07-01 — accepted on rawPredict for Claude 5 (verified live 2026-11-10).
		Safeguards:             true, // Claude Code auto-mode classifier — Vertex shares Anthropic's native request shape via BuildAnthropicResponsesRequestBody, so this is model-gated the same way as Anthropic direct's own model list (Sonnet 5 / Opus 4.7+ / Fable) via SupportsSafeguards.
		ThinkingBinding:        true, // thinking-binding-controls-2026-08-01 — accepted on rawPredict (verified live: "error" returns the binding 400, "drop_block" drops only the bound-elsewhere block).
		MidConvOutputConfig:    true, // mid-conversation-output-config-2026-07-01 — accepted on rawPredict (verified live 2026-12-09: Opus 5.5 and Sonnet 5.5 take it, a bad level 400s on messages.N.output_config.effort).
	},
	// AWS Bedrock — cite: A + B-header (definitive beta-header list).
	// Notably NOT supported per docs: MCP, Skills, FilesAPI, WebFetch,
	// WebSearch, CodeExecution, FastMode, TaskBudgets, AdvisorTool,
	// InferenceGeo, RedactThinking, AdvancedToolUse (full), PromptCachingScope.
	// ToolSearch and Compaction are InvokeModel-only on AWS (TS-bedrock,
	// B-compact) and are ON here because the Bedrock provider routes any
	// request that carries them to InvokeModel / InvokeModelWithResponseStream
	// instead of Converse (bedrock.go, InvokeModel section, #6825).
	schemas.Bedrock: {
		WebSearchNova: true, // nova_grounding — Responses path only
		CodeExecNova:  true, // nova_code_interpreter — Responses path only
		ComputerUse:   true, Bash: true, Memory: true, TextEditor: true,
		ToolSearch:             true, // tool-search-tool-2025-10-19 is InvokeModel-only per TS-bedrock; delivered via InvokeModel routing (see block comment)
		ContainerBasic:         true,
		StructuredOutputs:      true, // documented on Bedrock per A overview matrix
		Compaction:             true, // compact-2026-01-12 is InvokeModel-only per B-compact; delivered via InvokeModel routing (#6825)
		ContextEditing:         true, // context-management-2025-06-27 per B-header (bundles memory)
		ContextManagementField: true, // Bedrock accepts context_management body field
		InterleavedThinking:    true, // per B-header; model-allowlisted
		Context1M:              true, // Opus 4.6 / Sonnet 4.6 per A
		EagerInputStreaming:    true, // fine-grained-tool-streaming-2025-05-14 per B-header
		InputExamples:          true, // tool-examples-2025-10-29 per B-header (standalone; Bedrock doesn't accept the full advanced-tool-use-2025-11-20 bundle — see TestFilterBetaHeadersForProvider)
		// AdvancedToolUse intentionally OFF on Bedrock. The bundle header
		// (advanced-tool-use-2025-11-20) is not listed in B-header; only the
		// narrow tool-examples-2025-10-29 header is, gated via InputExamples above.
		ServiceTier:    true, // Bedrock handles service_tier via its own typed conversion
		FallbackCredit: true, // fallback-credit-2026-06-01 per docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-fallback-credit.html; -07-01 also enables it (verified live)
		Safeguards:     true, // Claude Code auto-mode classifier, model-gated via SupportsSafeguards (Sonnet 5 / Opus 4.7+ / Fable). Converse has no slot for this undocumented Anthropic-native field, so responsesUsesAnthropicInvokePath (bedrock.go) routes a safeguards-bearing request to InvokeModel — same pattern as Compaction/ToolSearch above (#6825) — which reuses this package's builder end to end and this flag applies there.

		ThinkingDisplayUpdates: true, // thinking-display-updates-2026-08-18 — accepted on Converse (verified live, beta in additionalModelRequestFields.anthropic_beta); InvokeModel carries the same body field.
		MidConvToolChanges:     true, // mid-conversation-tool-changes-2026-07-01 — InvokeModel only; responsesUsesAnthropicInvokePath routes requests carrying the blocks there.
		ThinkingBinding:        true, // thinking-binding-controls-2026-08-01 — honored on InvokeModel and Converse (verified live: "error" returns the binding 400, "drop_block" drops only the bound-elsewhere block; Converse returns no input_transformations).
		MidConvOutputConfig:    true, // mid-conversation-output-config-2026-07-01 — InvokeModel only, beta in the body (verified live 2026-12-09); Converse runs the reply at the effort in effect instead. A stray header is accepted on both APIs.
	},
	// Bedrock Mantle — same AWS-hosted Claude models as Bedrock, reached through
	// the native Anthropic Messages surface (/anthropic/v1/messages) instead of
	// Converse. Feature support is a property of the model+cloud, so this mirrors
	// schemas.Bedrock, with the *Nova flags below as the deliberate exception.
	//
	// ServerSideFallback stays OFF here. Mantle is "Claude in Amazon Bedrock", which
	// documents server-side fallback under "Features not supported"; the surface that
	// does support it is "Claude Platform on AWS"
	// (aws-external-anthropic.{region}.api.aws), a separate Anthropic-operated
	// endpoint Bifrost does not implement. FallbackCredit is a different feature and
	// is supported here.
	//
	// WebSearchNova / CodeExecNova are intentionally OFF here. They exist only to
	// keep web_search / code_interpreter tools so the Bedrock Converse/Responses
	// converter can rewrite them into nova_grounding / nova_code_interpreter.
	// Mantle uses the native Anthropic body builder, which never runs that
	// conversion, so leaving them on would forward an un-rewritten web_search /
	// code_interpreter tool that the endpoint rejects. Mantle's native surface
	// does not support the Anthropic web_search / code_execution server tools
	// either, so both stay false (no WebSearch / CodeExecution).
	//
	// StructuredOutputs is OFF (cite: SO-mantle-excl). AWS marks the whole
	// feature unsupported on this endpoint — both output_config.format (which is
	// why ToAnthropicChat/ResponsesRequest route this provider through the
	// synthetic bf_so_* tool) and strict tool use, which 400s with
	// "tools.0.custom.strict: Extra inputs are not permitted". Structured
	// outputs on AWS require Converse/InvokeModel on bedrock-runtime, i.e.
	// schemas.Bedrock, which keeps the flag on.
	schemas.BedrockMantle: {
		ComputerUse: true, Bash: true, Memory: true, TextEditor: true, ToolSearch: true,
		ContainerBasic:         true,
		Compaction:             true,
		ContextEditing:         true,
		ContextManagementField: true,
		InterleavedThinking:    true,
		Context1M:              true,
		EagerInputStreaming:    true,
		InputExamples:          true,
		ServiceTier:            true,
		FallbackCredit:         true, // same date as Bedrock; the AWS userguide covers bedrock-mantle
		MidConvToolChanges:     true, // mid-conversation-tool-changes-2026-07-01 — Opus 5 on Bedrock, enforced upstream.
		ThinkingDisplayUpdates: true, // thinking-display-updates-2026-08-18 — accepted on Mantle (verified live with the beta forwarded).
		Safeguards:             true,
		ThinkingBinding:        true, // thinking-binding-controls-2026-08-01 — accepted on Mantle (verified live: "error" returns the binding 400, "drop_block" drops only the bound-elsewhere block).
		MidConvOutputConfig:    true, // mid-conversation-output-config-2026-07-01 — verified live 2026-12-09 on Opus 5.5; Opus 5 rejects the field ("Extra inputs are not permitted") but accepts the header.
	},
	// Microsoft Azure AI Foundry — cite: A (most features azureAiBeta) +
	// Az-platform ("supports most of Claude's features"). Excluded per
	// Az-platform: Admin API, Models API, Message Batch API (not in scope).
	// TaskBudgets: not documented for Azure on the task-budgets feature page
	//     or the A overview matrix; flipped to false to match Bedrock/Vertex
	//     fail-closed treatment (override via BetaHeaderOverrides if needed).
	schemas.Azure: {
		WebSearch: true, WebSearchDynamic: true, WebFetch: true, CodeExecution: true,
		ComputerUse: true, Bash: true, Memory: true, TextEditor: true, ToolSearch: true,
		MCP: true, AdvancedToolUse: true, InputExamples: true, StructuredOutputs: true, PromptCachingScope: true,
		Compaction: true, ContextEditing: true, ContextManagementField: true, FilesAPI: true,
		InterleavedThinking: true, Skills: true, ContainerBasic: true, Context1M: true,
		RedactThinking:      true,
		EagerInputStreaming: true,
		// FastMode, InferenceGeo, AdvisorTool, TaskBudgets — not documented on Az-platform; leave off.
		ServiceTier:    true,
		FallbackCredit: true, // fallback credit is documented on Microsoft Foundry
		Safeguards:     true, // Claude Code auto-mode classifier — Azure shares Anthropic's native request shape via BuildAnthropicResponsesRequestBody, model-gated via SupportsSafeguards (Sonnet 5 / Opus 4.7+ / Fable), same as Vertex above.

		ThinkingDisplayUpdates: true, // thinking-display-updates-2026-08-18 — accepted on Foundry (verified live with the beta forwarded).
		MidConvToolChanges:     true, // mid-conversation-tool-changes-2026-07-01.
		ThinkingBinding:        true, // thinking-binding-controls-2026-08-01 — accepted on Foundry (verified live with the beta forwarded; the field alone 400s).
		MidConvOutputConfig:    true, // mid-conversation-output-config-2026-07-01 — accepted on Foundry (verified live 2026-12-09 on Sonnet 5.5).
	},
	schemas.DeepSeek: {
		WebSearch:              true,
		WebSearchDynamic:       true,
		ContainerBasic:         true,
		ContextManagementField: true,
		Compaction:             true,
		ContextEditing:         true,
		PromptCachingScope:     true,
		AdvancedToolUse:        true,
		InputExamples:          true,
		EagerInputStreaming:    true,
		StructuredOutputs:      true,
		InterleavedThinking:    true,
		ServiceTier:            true,
	},
	// Fireworks' Anthropic-compatible Messages endpoint (cite: FW-compat,
	// https://docs.fireworks.ai/tools-sdks/anthropic-compatibility), reached
	// through the use_anthropic_endpoints key/alias toggle.
	//
	// FW-compat's "Unsupported features" list is the source for every cell here:
	//   - "Server-side execution of tool families such as code execution,
	//     memory, web fetch, and web search is not supported" -> WebSearch,
	//     WebFetch, CodeExecution, Memory off. Forwarding one is a hard 400:
	//     'tools: server-side web search ("web_search_20250305") is not
	//     supported on this endpoint'.
	//   - "Fields such as caller and container are not supported" ->
	//     ContainerBasic off (caller is not a flag; allowed_callers rides
	//     AdvancedToolUse below).
	//   - "eager_input_streaming, cache_control, allowed_callers, and
	//     input_examples are not supported" -> EagerInputStreaming,
	//     AdvancedToolUse, InputExamples off. PromptCachingScope is off too,
	//     though note Bifrost only strips cache_control.scope, so the rest of
	//     cache_control still reaches an endpoint that rejects it.
	//   - "The output_config.speed option is not supported yet" -> FastMode off.
	//   - inference_geo is documented as deprecated there -> InferenceGeo off.
	//
	// ToolSearch is ON despite server-side tool search being unsupported:
	// FW-compat carves it out with "Tool search discovery and deferred tool
	// loading are supported", translating "the client-side tool-search
	// discovery and deferred-loading wire format only" and covering "both
	// Anthropic-native tool_search_tool_* tool names and clients that name
	// their discovery tool ToolSearch". This flag gates the tool type and
	// tool.defer_loading together, so turning it off would break a pattern the
	// endpoint implements. ServiceTier is ON per FW-compat's service_tier:
	// "priority".
	//
	// Everything not named above is undocumented on FW-compat and stays off,
	// fail-closed, matching how this map already treats undocumented Vertex and
	// Bedrock features. Function tools, tool_choice and thinking are never gated
	// here and keep working. Per-model overrides go through the capability
	// datasheet; beta headers stay controllable through
	// network_config.beta_header_overrides.
	schemas.Fireworks: {
		ToolSearch:  true,
		ServiceTier: true,
	},
	// Self-hosted vLLM and SGLang, reached through the same toggle.
	//
	// Neither project documents Anthropic server or client tools on its
	// /v1/messages surface, so unlike Fireworks above these cells are
	// fail-closed inference rather than citation. Supporting evidence:
	// SGLang's own report that the endpoint rejects built-in web_search_*
	// tools (sgl-project/sglang#22655), and vLLM's Anthropic layer being an
	// adapter onto an OpenAI ChatCompletionRequest, a shape with no
	// representation for Anthropic server tools. Revisit per project if either
	// starts documenting support; a single deployment can already opt back in
	// through the capability datasheet.
	schemas.VLLM: {},
	schemas.SGL:  {},
	// Databricks Anthropic Messages API (/ai-gateway/anthropic/v1/messages and
	// /serving-endpoints/anthropic/v1/messages). Databricks documents no feature list, so every
	// cell is from a live probe of both surfaces on 2026-12-10:
	//   - On: web_search (20250305 and 20260209), bash, text_editor, memory, computer_20251124,
	//     input_examples (with or without tool-examples-*), eager_input_streaming, strict tools and
	//     output_config.format, compaction, context_management edits, thinking.display "updates",
	//     and the context-1m, interleaved-thinking and fine-grained-tool-streaming betas all
	//     answered 200. Betas Databricks does not know are a 400, so the unknown-beta drop matters.
	//   - ToolSearch off: a request that makes Claude run a search answers 502 (7 tries, three
	//     models, both surfaces, with and without the beta).
	//   - Off with a 400: web_fetch, code_execution, skills, advisor, fast mode, service_tier,
	//     cache_control.scope, redact-thinking, files-api, advanced-tool-use-*, cache-diagnosis.
	//     MCP is a 403 while the workspace preview is off.
	//   - Off, unverified: task budgets (400 on Sonnet 4.6), server-side fallback, fallback
	//     credit, mid-conversation tool changes and output config, thinking binding, safeguards
	//     and inference_geo. Their beta headers are accepted, but no request using them was run.
	schemas.Databricks: {
		WebSearch: true, WebSearchDynamic: true,
		ComputerUse: true, Bash: true, Memory: true, TextEditor: true,
		InputExamples:          true,
		StructuredOutputs:      true,
		Compaction:             true,
		ContextEditing:         true,
		ContextManagementField: true,
		InterleavedThinking:    true,
		Context1M:              true,
		EagerInputStreaming:    true,
		ThinkingDisplayUpdates: true,
	},
	// GitHub documents no feature list, so the cells are what the first-party
	// VS Code Copilot Chat client sends. Tool search works with no beta header or
	// advanced-tool-use-2025-11-20, but tool-search-tool-2025-10-19 is a 400.
	schemas.GithubCopilot: {
		ToolSearch:             true,
		ToolSearchHeaderless:   true,
		AdvancedToolUse:        true,
		ContextEditing:         true,
		ContextManagementField: true,
		InterleavedThinking:    true,
	},
}

// ==================== REQUEST TYPES ====================

// AnthropicTextRequest represents an Anthropic text completion request
type AnthropicTextRequest struct {
	Model             string   `json:"model"`
	Prompt            string   `json:"prompt"`
	MaxTokensToSample int      `json:"max_tokens_to_sample"`
	Temperature       *float64 `json:"temperature,omitempty"`
	TopP              *float64 `json:"top_p,omitempty"`
	TopK              *int     `json:"top_k,omitempty"`
	Stream            *bool    `json:"stream,omitempty"`
	StopSequences     []string `json:"stop_sequences,omitempty"`

	// Bifrost specific field (only parsed when converting from Provider -> Bifrost request)
	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"`
}

// GetExtraParams implements the RequestBodyWithExtraParams interface
func (req *AnthropicTextRequest) GetExtraParams() map[string]interface{} {
	return req.ExtraParams
}

// IsStreamingRequested implements the StreamingRequest interface
func (req *AnthropicTextRequest) IsStreamingRequested() bool {
	return req.Stream != nil && *req.Stream
}

// AnthropicTaskBudget represents an advisory token budget for a full agentic loop (output_config.task_budget).
// The model sees a running countdown and uses it to prioritize work and finish gracefully.
// Requires beta header "task-budgets-2026-03-13". Minimum total: 20 000 tokens.
// This is advisory, not a hard cap — use max_tokens as the per-request hard ceiling.
type AnthropicTaskBudget struct {
	Type      string `json:"type"`                // always "tokens"
	Total     int    `json:"total"`               // total advisory token budget across the agentic loop
	Remaining *int   `json:"remaining,omitempty"` // optional; tracks remaining tokens for client-side compaction
}

// AnthropicOutputConfig represents the GA structured outputs config (output_config.format),
// the effort parameter (output_config.effort), and the task budget (output_config.task_budget).
type AnthropicOutputConfig struct {
	Format     json.RawMessage      `json:"format,omitempty"`      // JSON schema for structured outputs
	Effort     *string              `json:"effort,omitempty"`      // "low" | "medium" | "high" | "xhigh" | "max"
	TaskBudget *AnthropicTaskBudget `json:"task_budget,omitempty"` // advisory token budget; requires task-budgets-2026-03-13 beta header
}

// AnthropicContainerSkill represents a single skill attached to a container.
// Requires beta header "skills-2025-10-02".
type AnthropicContainerSkill struct {
	SkillID string  `json:"skill_id"`          // Unique identifier for the skill
	Type    string  `json:"type"`              // "anthropic" (built-in) | "custom" (user-defined)
	Version *string `json:"version,omitempty"` // Optional version pin
}

// AnthropicContainerObject represents the object form of the container field:
// { id?: string, skills?: [...] }. The skills[] array is gated by the
// skills-2025-10-02 beta header; a bare id-only container is GA.
type AnthropicContainerObject struct {
	ID     *string                   `json:"id,omitempty"`
	Skills []AnthropicContainerSkill `json:"skills,omitempty"`
}

// AnthropicContainer is the "container" field on AnthropicMessageRequest.
// Per Anthropic docs it can be either a bare string (container id) or an
// object with id+skills[]. The object-with-skills form requires beta header
// "skills-2025-10-02"; the string form is GA.
// Source: https://platform.claude.com/docs/en/api/messages/create
type AnthropicContainer struct {
	ContainerStr    *string
	ContainerObject *AnthropicContainerObject
}

// MarshalJSON encodes the union as either a raw string or the object form.
func (c AnthropicContainer) MarshalJSON() ([]byte, error) {
	if c.ContainerStr != nil && c.ContainerObject != nil {
		return nil, fmt.Errorf("both ContainerStr and ContainerObject are set; only one should be non-nil")
	}
	if c.ContainerStr != nil {
		return providerUtils.MarshalSorted(*c.ContainerStr)
	}
	if c.ContainerObject != nil {
		return providerUtils.MarshalSorted(c.ContainerObject)
	}
	return providerUtils.MarshalSorted(nil)
}

// UnmarshalJSON decodes either a string or the object form into the union.
// Clears the inactive arm on each success so a reused struct never ends up
// with both fields populated (which MarshalJSON rejects). Explicitly handles
// JSON null. Matches the ChatContainer / ChatToolChoice union patterns.
func (c *AnthropicContainer) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		c.ContainerStr = nil
		c.ContainerObject = nil
		return nil
	}
	var s string
	if err := sonic.Unmarshal(data, &s); err == nil {
		c.ContainerStr = &s
		c.ContainerObject = nil
		return nil
	}
	var obj AnthropicContainerObject
	if err := sonic.Unmarshal(data, &obj); err == nil {
		c.ContainerStr = nil
		c.ContainerObject = &obj
		return nil
	}
	return fmt.Errorf("container field is neither a string nor a container object")
}

// AnthropicMessageRequest represents an Anthropic messages API request
type AnthropicMessageRequest struct {
	Model             string                 `json:"model"`
	MaxTokens         int                    `json:"max_tokens"`
	Messages          []AnthropicMessage     `json:"messages"`
	Metadata          *AnthropicMetaData     `json:"metadata,omitempty"`
	System            *AnthropicContent      `json:"system,omitempty"`
	CacheControl      *schemas.CacheControl  `json:"cache_control,omitempty"`
	Temperature       *float64               `json:"temperature,omitempty"`
	TopP              *float64               `json:"top_p,omitempty"`
	TopK              *int                   `json:"top_k,omitempty"`
	StopSequences     []string               `json:"stop_sequences,omitempty"`
	Stream            *bool                  `json:"stream,omitempty"`
	Tools             []AnthropicTool        `json:"tools,omitempty"`
	ToolChoice        *AnthropicToolChoice   `json:"tool_choice,omitempty"`
	MCPServers        []AnthropicMCPServerV2 `json:"mcp_servers,omitempty"` // Simplified server definitions (mcp-client-2025-11-20)
	Thinking          *AnthropicThinking     `json:"thinking,omitempty"`
	OutputFormat      json.RawMessage        `json:"output_format,omitempty"` // Beta: requires header "anthropic-beta": "structured-outputs-2025-11-13" (json.RawMessage preserves key ordering)
	OutputConfig      *AnthropicOutputConfig `json:"output_config,omitempty"` // GA: structured outputs without beta header
	Speed             *string                `json:"speed,omitempty"`         // "fast" for fast mode (Opus 4.6 and 4.7+, requires fast-mode beta header)
	ServiceTier       *string                `json:"service_tier,omitempty"`  // "auto" or "standard_only"
	InferenceGeo      *string                `json:"inference_geo,omitempty"` // the geographic region for inference processing. If not specified, the workspace's default_inference_geo is used.
	ContextManagement *ContextManagement     `json:"context_management,omitempty"`
	Container         *AnthropicContainer    `json:"container,omitempty"`   // string id OR object with skills[]; skills require skills-2025-10-02 beta
	Diagnostics       *AnthropicDiagnostics  `json:"diagnostics,omitempty"` // cache diagnostics opt-in; requires cache-diagnosis-2026-04-07 beta (Anthropic API only)
	// FallbackCreditToken redeems the credit minted by a prior refusal, repricing
	// the retry's cache writes. Requires the fallback-credit beta header, and is
	// rejected on count_tokens.
	FallbackCreditToken *string `json:"fallback_credit_token,omitempty"`

	// Safeguards carries Claude Code's auto-mode server-side classifier request
	// (opaque shape, undocumented; see the Claude Code gateway compatibility guide's
	// feature pass-through section). Claude API only; stripped elsewhere fail-closed.
	Safeguards json.RawMessage `json:"safeguards,omitempty"`

	// Extra params for advanced use cases
	ExtraParams map[string]interface{} `json:"-"`

	// Fallbacks is the overloaded request-level "fallbacks" field, either an array of
	// entries (Bifrost "provider/model" strings and/or native {"model": ...} objects)
	// or the bare string preset "default" (Opus 5 default fallback routing). See
	// AnthropicFallbacks, which models both shapes behind one type.
	Fallbacks *AnthropicFallbacks `json:"fallbacks,omitempty"`

	// Internal field to track whether to strip scope from cache control blocks (for Vertex + prompt caching scope)
	stripCacheControlScope bool `json:"-"`

	// maxTokensSent records that the decoded request carried a non-null top-level
	// max_tokens member. MaxTokens is a plain int, so without it an explicit 0 (a valid
	// prompt-cache pre-warm) cannot be told apart from an omitted field, and the
	// converter would replace it with the model's output budget.
	maxTokensSent bool `json:"-"`
}

// AnthropicNativeFallback is one entry of Anthropic's native server-side fallback
// list (beta server-side-fallback-2026-06-01): a model to retry the request on when
// the primary model refuses, with optional per-attempt max_tokens/thinking overrides.
// Every field except Model overrides the corresponding request-level value for
// that attempt only. Carried verbatim: the per-attempt gates (e.g. whether the
// fallback model supports fast mode or the effort parameter) belong to Anthropic,
// which validates the request against every named model up front.
type AnthropicNativeFallback struct {
	Model        string                 `json:"model"`
	MaxTokens    *int                   `json:"max_tokens,omitempty"`
	Thinking     *AnthropicThinking     `json:"thinking,omitempty"`
	OutputConfig *AnthropicOutputConfig `json:"output_config,omitempty"`
	Speed        *string                `json:"speed,omitempty"` // "standard" | "fast"
}

// AnthropicFallbackEntry is one entry of the overloaded request-level "fallbacks"
// field, which carries two unrelated features that share the same wire key,
// disambiguated by element shape:
//   - a JSON string ("provider/model") is a Bifrost cross-provider fallback;
//   - a JSON object ({"model": ...}) is an Anthropic native server-side fallback.
//
// Exactly one field is set after unmarshalling.
type AnthropicFallbackEntry struct {
	BifrostModel string                   // set when the entry is a "provider/model" string
	Native       *AnthropicNativeFallback // set when the entry is a native {"model": ...} object
}

// UnmarshalJSON dispatches on the first non-space byte: '"' → Bifrost string,
// '{' → Anthropic native object.
func (e *AnthropicFallbackEntry) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return fmt.Errorf("empty fallback entry")
	}
	switch trimmed[0] {
	case '"':
		return sonic.Unmarshal(trimmed, &e.BifrostModel)
	case '{':
		var native AnthropicNativeFallback
		if err := sonic.Unmarshal(trimmed, &native); err != nil {
			return err
		}
		e.Native = &native
		return nil
	default:
		return fmt.Errorf("fallback entry must be a string or object, got: %s", trimmed)
	}
}

// MarshalJSON re-emits whichever form is set.
func (e AnthropicFallbackEntry) MarshalJSON() ([]byte, error) {
	if e.Native != nil {
		return sonic.Marshal(e.Native)
	}
	return sonic.Marshal(e.BifrostModel)
}

// AnthropicFallbacks models the overloaded request-level "fallbacks" field, which is
// either an array of entries (AnthropicFallbackEntry) or a bare string preset —
// currently only "default" (Opus 5 default fallback routing, which needs the superset
// server-side-fallback-2026-07-01 beta header). Exactly one form is set; the custom
// (Un)MarshalJSON lets it sit in the request struct and (de)serialize natively,
// dispatching on wire shape the same way AnthropicFallbackEntry does per element.
type AnthropicFallbacks struct {
	Entries []AnthropicFallbackEntry // the array form
	Preset  string                   // the bare-string form, e.g. "default"
}

// UnmarshalJSON dispatches on shape: a JSON string is a preset, an array is entries.
func (f *AnthropicFallbacks) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	if trimmed[0] == '"' {
		return sonic.Unmarshal(trimmed, &f.Preset)
	}
	return sonic.Unmarshal(trimmed, &f.Entries)
}

// MarshalJSON re-emits whichever form is set (preset wins if both are somehow set).
func (f AnthropicFallbacks) MarshalJSON() ([]byte, error) {
	if f.Preset != "" {
		return sonic.Marshal(f.Preset)
	}
	return sonic.Marshal(f.Entries)
}

// bifrostFallbackModels returns the Bifrost cross-provider fallback "provider/model" strings.
func (req *AnthropicMessageRequest) bifrostFallbackModels() []string {
	var out []string
	if req.Fallbacks == nil {
		return out
	}
	for _, f := range req.Fallbacks.Entries {
		if f.Native == nil && f.BifrostModel != "" {
			out = append(out, f.BifrostModel)
		}
	}
	return out
}

// nativeFallbacks returns the Anthropic native server-side fallback entries.
func (req *AnthropicMessageRequest) nativeFallbacks() []AnthropicNativeFallback {
	var out []AnthropicNativeFallback
	if req.Fallbacks == nil {
		return out
	}
	for _, f := range req.Fallbacks.Entries {
		if f.Native != nil {
			out = append(out, *f.Native)
		}
	}
	return out
}

// fallbacksDefaultRouting reports whether the request uses the fallbacks:"default"
// form (Opus 5 default fallback routing), which needs the superset
// server-side-fallback-2026-07-01 beta header rather than -2026-06-01.
func (req *AnthropicMessageRequest) fallbacksDefaultRouting() bool {
	return req.Fallbacks != nil && req.Fallbacks.Preset == "default"
}

// SetStripCacheControlScope sets the stripCacheControlScope flag
func (req *AnthropicMessageRequest) SetStripCacheControlScope(strip bool) {
	req.stripCacheControlScope = strip
}

// GetExtraParams implements the RequestBodyWithExtraParams interface
func (req *AnthropicMessageRequest) GetExtraParams() map[string]interface{} {
	return req.ExtraParams
}

// SetExtraParams implements the integration router's extra-parameter setter.
func (req *AnthropicMessageRequest) SetExtraParams(params map[string]interface{}) {
	req.ExtraParams = params
}

type AnthropicMetaData struct {
	UserID *string `json:"user_id"`
}

// AnthropicDiagnostics is the request-side cache diagnostics opt-in
// (cache-diagnosis-2026-04-07 beta). PreviousMessageID is the prior response id
// to compare prompt prefixes against; it is sent as JSON null on the first turn
// to opt in, so previous_message_id is never omitted.
type AnthropicDiagnostics struct {
	PreviousMessageID *string `json:"previous_message_id"`
}

type AnthropicThinking struct {
	Type         string  `json:"type"`                    // "enabled", "disabled", "adaptive", or "between_tools"
	BudgetTokens *int    `json:"budget_tokens,omitempty"` // Only for type "enabled" (not supported on Opus 4.7+)
	Display      *string `json:"display,omitempty"`       // "summarized" | "omitted" | "updates" (beta) — controls whether thinking content appears in the response (Opus 4.7+)

	BlockBinding *AnthropicThinkingBlockBinding `json:"block_binding,omitempty"` // thinking-binding-controls beta; adaptive/enabled only
}

// AnthropicThinkingBlockBinding is thinking.block_binding: what the API does with a
// thinking block whose signature fails the conversation prefix check.
type AnthropicThinkingBlockBinding struct {
	PrefixMismatchBehavior *string `json:"prefix_mismatch_behavior,omitempty"` // "error" | "drop_block"; nil = model default
}

type ContextManagementEditType string

const (
	ContextManagementEditTypeClearToolUses ContextManagementEditType = "clear_tool_uses_20250919"
	ContextManagementEditTypeClearThinking ContextManagementEditType = "clear_thinking_20251015"
	ContextManagementEditTypeCompact       ContextManagementEditType = "compact_20260112"
)

type CompactManagementEditTypeAndValueObject struct {
	Type  string `json:"type"`
	Value *int   `json:"value,omitempty"`
}

type CompactManagementEditTypeAndValue struct {
	TypeAndValueString *string
	TypeAndValueObject *CompactManagementEditTypeAndValueObject
}

// MarshalJSON implements custom JSON marshalling for CompactManagementEditTypeAndValue.
// It marshals either TypeAndValueString or TypeAndValueObject directly without wrapping.
func (tv CompactManagementEditTypeAndValue) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if tv.TypeAndValueString != nil && tv.TypeAndValueObject != nil {
		return nil, fmt.Errorf("both TypeAndValueString and TypeAndValueObject are set; only one should be non-nil")
	}

	if tv.TypeAndValueString != nil {
		return providerUtils.MarshalSorted(*tv.TypeAndValueString)
	}
	if tv.TypeAndValueObject != nil {
		return providerUtils.MarshalSorted(tv.TypeAndValueObject)
	}
	return providerUtils.MarshalSorted(nil)
}

// UnmarshalJSON implements custom JSON unmarshalling for CompactManagementEditTypeAndValue.
// It determines whether the field is a string or object and assigns to the appropriate field.
func (tv *CompactManagementEditTypeAndValue) UnmarshalJSON(data []byte) error {
	// First, try to unmarshal as a direct string
	var typeAndValueString string
	if err := sonic.Unmarshal(data, &typeAndValueString); err == nil {
		tv.TypeAndValueString = &typeAndValueString
		return nil
	}

	// Try to unmarshal as an object
	var objectContent CompactManagementEditTypeAndValueObject
	if err := sonic.Unmarshal(data, &objectContent); err == nil {
		tv.TypeAndValueObject = &objectContent
		return nil
	}

	return fmt.Errorf("field is neither a string nor a CompactManagementEditTypeAndValueObject")
}

type CompactManagementEditConfig struct {
	Trigger              *CompactManagementEditTypeAndValue `json:"trigger,omitempty"`
	PauseAfterCompaction *bool                              `json:"pause_after_compaction,omitempty"`
	Instructions         *string                            `json:"instructions,omitempty"`
}

type CompactManagementEditClearThinking struct {
	Keep *CompactManagementEditTypeAndValue `json:"keep,omitempty"`
}

type ClearToolInputs struct {
	ClearToolInputsBoolean *bool
	ClearToolInputsArray   []string
}

// MarshalJSON implements custom JSON marshalling for ClearToolInputs.
// It marshals either ClearToolInputsBoolean or ClearToolInputsArray directly without wrapping.
func (ct ClearToolInputs) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if ct.ClearToolInputsBoolean != nil && ct.ClearToolInputsArray != nil {
		return nil, fmt.Errorf("both ClearToolInputsBoolean and ClearToolInputsArray are set; only one should be non-nil")
	}

	if ct.ClearToolInputsBoolean != nil {
		return providerUtils.MarshalSorted(*ct.ClearToolInputsBoolean)
	}
	if ct.ClearToolInputsArray != nil {
		return providerUtils.MarshalSorted(ct.ClearToolInputsArray)
	}
	return providerUtils.MarshalSorted(nil)
}

// UnmarshalJSON implements custom JSON unmarshalling for ClearToolInputs.
// It determines whether the field is a boolean or array of strings and assigns to the appropriate field.
func (ct *ClearToolInputs) UnmarshalJSON(data []byte) error {
	// First, try to unmarshal as a boolean
	var clearToolInputsBoolean bool
	if err := sonic.Unmarshal(data, &clearToolInputsBoolean); err == nil {
		ct.ClearToolInputsBoolean = &clearToolInputsBoolean
		return nil
	}

	// Try to unmarshal as a direct array of strings
	var arrayContent []string
	if err := sonic.Unmarshal(data, &arrayContent); err == nil {
		ct.ClearToolInputsArray = arrayContent
		return nil
	}

	return fmt.Errorf("clear_tool_inputs field is neither a boolean nor an array of strings")
}

type CompactManagementEditClearToolUses struct {
	ClearToolInputs *ClearToolInputs                   `json:"clear_tool_inputs,omitempty"`
	ClearAtLast     *CompactManagementEditTypeAndValue `json:"clear_at_last,omitempty"`
	Keep            *CompactManagementEditTypeAndValue `json:"keep,omitempty"`
	ExcludeTools    []string                           `json:"exclude_tools,omitempty"`
	Trigger         *CompactManagementEditTypeAndValue `json:"trigger,omitempty"`
}

type ContextManagementEdit struct {
	Type ContextManagementEditType `json:"type"`
	*CompactManagementEditConfig
	*CompactManagementEditClearThinking
	*CompactManagementEditClearToolUses
}

func (edit ContextManagementEdit) MarshalJSON() ([]byte, error) {
	// Create a base map with the type field
	type Alias ContextManagementEdit

	// Marshal based on the type
	switch edit.Type {
	case ContextManagementEditTypeCompact:
		if edit.CompactManagementEditConfig == nil {
			return providerUtils.MarshalSorted(struct {
				Type ContextManagementEditType `json:"type"`
			}{
				Type: edit.Type,
			})
		}
		return providerUtils.MarshalSorted(struct {
			Type ContextManagementEditType `json:"type"`
			*CompactManagementEditConfig
		}{
			Type:                        edit.Type,
			CompactManagementEditConfig: edit.CompactManagementEditConfig,
		})
	case ContextManagementEditTypeClearThinking:
		if edit.CompactManagementEditClearThinking == nil {
			return nil, fmt.Errorf("compact management edit clear thinking is nil for type clear_thinking_20251015")
		}
		return providerUtils.MarshalSorted(struct {
			Type ContextManagementEditType `json:"type"`
			*CompactManagementEditClearThinking
		}{
			Type:                               edit.Type,
			CompactManagementEditClearThinking: edit.CompactManagementEditClearThinking,
		})
	case ContextManagementEditTypeClearToolUses:
		if edit.CompactManagementEditClearToolUses == nil {
			return nil, fmt.Errorf("compact management edit clear tool uses is nil for type clear_tool_uses_20250919")
		}
		return providerUtils.MarshalSorted(struct {
			Type ContextManagementEditType `json:"type"`
			*CompactManagementEditClearToolUses
		}{
			Type:                               edit.Type,
			CompactManagementEditClearToolUses: edit.CompactManagementEditClearToolUses,
		})
	default:
		return nil, fmt.Errorf("unknown context management edit type: %s", edit.Type)
	}
}

func (edit *ContextManagementEdit) UnmarshalJSON(data []byte) error {
	// First, peek at the type field to determine which variant to unmarshal
	var typeStruct struct {
		Type ContextManagementEditType `json:"type"`
	}
	if err := sonic.Unmarshal(data, &typeStruct); err != nil {
		return fmt.Errorf("failed to peek at type field: %w", err)
	}

	// Set the type
	edit.Type = typeStruct.Type

	// Based on the type, unmarshal into the appropriate variant
	switch typeStruct.Type {
	case ContextManagementEditTypeCompact:
		var config CompactManagementEditConfig
		if err := sonic.Unmarshal(data, &config); err != nil {
			return fmt.Errorf("failed to unmarshal compact management edit config: %w", err)
		}
		edit.CompactManagementEditConfig = &config
		return nil

	case ContextManagementEditTypeClearThinking:
		var clearThinking CompactManagementEditClearThinking
		if err := sonic.Unmarshal(data, &clearThinking); err != nil {
			return fmt.Errorf("failed to unmarshal compact management edit clear thinking: %w", err)
		}
		edit.CompactManagementEditClearThinking = &clearThinking
		return nil

	case ContextManagementEditTypeClearToolUses:
		var clearToolUses CompactManagementEditClearToolUses
		if err := sonic.Unmarshal(data, &clearToolUses); err != nil {
			return fmt.Errorf("failed to unmarshal compact management edit clear tool uses: %w", err)
		}
		edit.CompactManagementEditClearToolUses = &clearToolUses
		return nil

	default:
		return fmt.Errorf("unknown context management edit type: %s", typeStruct.Type)
	}
}

type ContextManagement struct {
	Edits []ContextManagementEdit `json:"edits,omitempty"`
}

// IsStreamingRequested implements the StreamingRequest interface
func (req *AnthropicMessageRequest) IsStreamingRequested() bool {
	return req.Stream != nil && *req.Stream
}

// Known fields for AnthropicMessageRequest
var anthropicMessageRequestKnownFields = map[string]bool{
	"model":                 true,
	"max_tokens":            true,
	"messages":              true,
	"metadata":              true,
	"system":                true,
	"cache_control":         true,
	"temperature":           true,
	"top_p":                 true,
	"top_k":                 true,
	"stop_sequences":        true,
	"stream":                true,
	"tools":                 true,
	"tool_choice":           true,
	"mcp_servers":           true,
	"thinking":              true,
	"output_format":         true,
	"output_config":         true,
	"speed":                 true,
	"service_tier":          true,
	"inference_geo":         true,
	"context_management":    true,
	"container":             true,
	"diagnostics":           true,
	"fallback_credit_token": true,
	"safeguards":            true,
	"extra_params":          true,
	"fallbacks":             true,
}

// UnmarshalJSON implements custom JSON unmarshalling for AnthropicMessageRequest.
// This captures all unregistered fields into ExtraParams.
func (req *AnthropicMessageRequest) UnmarshalJSON(data []byte) error {
	// Create an alias type to avoid infinite recursion
	type Alias AnthropicMessageRequest

	// First, unmarshal into the alias to populate all known fields
	aux := &struct {
		*Alias
	}{
		Alias: (*Alias)(req),
	}

	if err := sonic.Unmarshal(data, aux); err != nil {
		return err
	}

	extractAnthropicMessageRequestUnknownFields(data, req)

	// Compact known json.RawMessage fields for deterministic cache keys
	if len(req.OutputFormat) > 0 {
		var buf bytes.Buffer
		if err := json.Compact(&buf, req.OutputFormat); err == nil {
			req.OutputFormat = json.RawMessage(buf.Bytes())
		}
	}
	if req.OutputConfig != nil && len(req.OutputConfig.Format) > 0 {
		var buf bytes.Buffer
		if err := json.Compact(&buf, req.OutputConfig.Format); err == nil {
			req.OutputConfig.Format = json.RawMessage(buf.Bytes())
		}
	}
	if len(req.Safeguards) > 0 {
		var buf bytes.Buffer
		if err := json.Compact(&buf, req.Safeguards); err == nil {
			req.Safeguards = json.RawMessage(buf.Bytes())
		}
	}

	return nil
}

// extractAnthropicMessageRequestUnknownFields scans only the top-level object,
// avoiding a second decode and RawMessage copy for every known request field.
func extractAnthropicMessageRequestUnknownFields(data []byte, req *AnthropicMessageRequest) {
	gjson.ParseBytes(data).ForEach(func(key, value gjson.Result) bool {
		keyString := key.String()
		// The decoder folds member names by lowercasing, so this does too (EqualFold
		// would also fold U+017F to "s", which the decoder does not bind). Any non-null
		// occurrence counts, which also covers duplicate keys.
		if value.Type != gjson.Null && strings.ToLower(keyString) == "max_tokens" {
			req.maxTokensSent = true
		}
		if anthropicMessageRequestKnownFields[keyString] {
			return true
		}

		if req.ExtraParams == nil {
			req.ExtraParams = make(map[string]interface{})
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, []byte(value.Raw)); err == nil {
			req.ExtraParams[keyString] = json.RawMessage(buf.Bytes())
		} else {
			req.ExtraParams[keyString] = json.RawMessage(value.Raw)
		}
		return true
	})
}

// MarshalJSON implements custom JSON marshalling for AnthropicMessageRequest.
// It validates that OutputFormat and OutputConfig are mutually exclusive.
// When stripCacheControlScope is true (for Vertex + prompt caching scope), it strips
// the scope field from all cache control blocks in tools, system, and messages.
func (req *AnthropicMessageRequest) MarshalJSON() ([]byte, error) {
	// Validation: ensure OutputFormat and OutputConfig are not both set
	if req.OutputFormat != nil && req.OutputConfig != nil {
		return nil, fmt.Errorf("both OutputFormat and OutputConfig are set; only one should be non-nil")
	}

	// Use alias type to avoid infinite recursion
	type Alias AnthropicMessageRequest

	// If stripCacheControlScope is enabled, create a copy and strip scope from all cache control blocks
	if req.stripCacheControlScope {
		reqCopy := *req
		reqCopy.stripCacheControlScope = false

		// Strip scope from top-level cache_control
		if reqCopy.CacheControl != nil && reqCopy.CacheControl.Scope != nil {
			cc := *reqCopy.CacheControl
			cc.Scope = nil
			reqCopy.CacheControl = &cc
		}

		// Strip scope from tools
		if len(reqCopy.Tools) > 0 {
			toolsCopy := make([]AnthropicTool, len(reqCopy.Tools))
			for i, tool := range reqCopy.Tools {
				toolsCopy[i] = tool
				if tool.CacheControl != nil && tool.CacheControl.Scope != nil {
					// Create a copy of cache control without scope
					toolsCopy[i].CacheControl = &schemas.CacheControl{
						Type: tool.CacheControl.Type,
						TTL:  tool.CacheControl.TTL,
						// Scope is intentionally omitted
					}
				}
			}
			reqCopy.Tools = toolsCopy
		}

		// Strip scope from system content
		if reqCopy.System != nil {
			reqCopy.System = stripScopeFromContent(reqCopy.System)
		}

		// Strip scope from messages
		if len(reqCopy.Messages) > 0 {
			messagesCopy := make([]AnthropicMessage, len(reqCopy.Messages))
			for i, msg := range reqCopy.Messages {
				messagesCopy[i] = msg
				messagesCopy[i].Content = *stripScopeFromContent(&msg.Content)
			}
			reqCopy.Messages = messagesCopy
		}

		return providerUtils.MarshalSorted((*Alias)(&reqCopy))
	}

	return providerUtils.MarshalSorted((*Alias)(req))
}

// stripScopeFromContent strips scope from all cache control blocks in content
func stripScopeFromContent(content *AnthropicContent) *AnthropicContent {
	if content == nil {
		return nil
	}

	result := &AnthropicContent{
		ContentStr: content.ContentStr,
	}

	if len(content.ContentBlocks) > 0 {
		blocksCopy := make([]AnthropicContentBlock, len(content.ContentBlocks))
		for i, block := range content.ContentBlocks {
			blocksCopy[i] = block
			if block.CacheControl != nil && block.CacheControl.Scope != nil {
				// Create a copy of cache control without scope
				blocksCopy[i].CacheControl = &schemas.CacheControl{
					Type: block.CacheControl.Type,
					TTL:  block.CacheControl.TTL,
					// Scope is intentionally omitted
				}
			}
		}
		result.ContentBlocks = blocksCopy
	}

	return result
}

type AnthropicMessageRole string

const (
	AnthropicMessageRoleUser      AnthropicMessageRole = "user"
	AnthropicMessageRoleAssistant AnthropicMessageRole = "assistant"
	AnthropicMessageRoleSystem    AnthropicMessageRole = "system"
)

// AnthropicMessage represents a message in Anthropic format
type AnthropicMessage struct {
	Role         AnthropicMessageRole          `json:"role"`                    // "user", "assistant", "system"
	Content      AnthropicContent              `json:"content"`                 // Array of content blocks
	OutputConfig *AnthropicMessageOutputConfig `json:"output_config,omitempty"` // per-message effort on role:"system" (beta mid-conversation-output-config)
}

// AnthropicMessageOutputConfig is the per-message output_config Anthropic accepts on a
// role:"system" message under beta mid-conversation-output-config-2026-07-01. Only effort
// is documented there; the message carries an empty content array when it exists solely to
// change the effort level, and such a message is exempt from the mid-conversation system
// placement rules.
type AnthropicMessageOutputConfig struct {
	Effort *string `json:"effort,omitempty"` // "low" | "medium" | "high" | "xhigh" | "max"
}

// AnthropicContent represents content that can be either string or array of blocks
type AnthropicContent struct {
	ContentStr    *string
	ContentBlocks []AnthropicContentBlock
	// ContentObj marshals as a single bare object (not wrapped in an array).
	// Used for fields Anthropic types as a single object, e.g. advisor_tool_result.content.
	ContentObj *AnthropicContentBlock
}

// MarshalJSON implements custom JSON marshalling for AnthropicContent.
// It marshals either ContentStr or ContentBlocks directly without wrapping.
func (mc AnthropicContent) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if mc.ContentStr != nil && mc.ContentBlocks != nil {
		return nil, fmt.Errorf("both ContentStr and ContentBlocks are set; only one should be non-nil")
	}

	if mc.ContentStr != nil {
		return providerUtils.MarshalSorted(*mc.ContentStr)
	}
	if mc.ContentObj != nil {
		data, err := providerUtils.MarshalSorted(mc.ContentObj)
		// Anthropic requires tool_references on a search result even when the search
		// found nothing; omitempty would drop an empty list.
		if err == nil && mc.ContentObj.Type == AnthropicContentBlockTypeToolSearchToolSearchResult && len(mc.ContentObj.ToolReferences) == 0 {
			return providerUtils.SetRawJSONField(data, "tool_references", []byte("[]"))
		}
		return data, err
	}
	if mc.ContentBlocks != nil {
		return providerUtils.MarshalSorted(mc.ContentBlocks)
	}
	// If both are nil, return empty array instead of null.
	// Anthropic's API requires content to be an array, not null.
	return []byte("[]"), nil
}

// UnmarshalJSON implements custom JSON unmarshalling for AnthropicContent.
// It determines whether "content" is a string or array and assigns to the appropriate field.
func (mc *AnthropicContent) UnmarshalJSON(data []byte) error {
	// First, try to unmarshal as a direct string
	var stringContent string
	if err := sonic.Unmarshal(data, &stringContent); err == nil {
		mc.ContentStr = &stringContent
		return nil
	}

	// Try to unmarshal as a direct array of ContentBlock
	var arrayContent []AnthropicContentBlock
	if err := sonic.Unmarshal(data, &arrayContent); err == nil {
		mc.ContentBlocks = arrayContent
		return nil
	}

	// Try to unmarshal as a single ContentBlock object (e.g., web_search_tool_result_error)
	// If successful, wrap it in an array
	var singleBlock AnthropicContentBlock
	if err := sonic.Unmarshal(data, &singleBlock); err == nil && singleBlock.Type != "" {
		mc.ContentBlocks = []AnthropicContentBlock{singleBlock}
		return nil
	}

	return fmt.Errorf("content field is neither a string nor an array of ContentBlock")
}

type AnthropicContentBlockType string

const (
	AnthropicContentBlockTypeText                              AnthropicContentBlockType = "text"
	AnthropicContentBlockTypeImage                             AnthropicContentBlockType = "image"
	AnthropicContentBlockTypeDocument                          AnthropicContentBlockType = "document"
	AnthropicContentBlockTypeSearchResult                      AnthropicContentBlockType = "search_result"
	AnthropicContentBlockTypeToolUse                           AnthropicContentBlockType = "tool_use"
	AnthropicContentBlockTypeServerToolUse                     AnthropicContentBlockType = "server_tool_use"
	AnthropicContentBlockTypeToolResult                        AnthropicContentBlockType = "tool_result"
	AnthropicContentBlockTypeWebSearchToolResult               AnthropicContentBlockType = "web_search_tool_result"
	AnthropicContentBlockTypeWebSearchToolResultError          AnthropicContentBlockType = "web_search_tool_result_error"
	AnthropicContentBlockTypeWebSearchResult                   AnthropicContentBlockType = "web_search_result"
	AnthropicContentBlockTypeWebFetchToolResult                AnthropicContentBlockType = "web_fetch_tool_result"
	AnthropicContentBlockTypeCodeExecutionToolResult           AnthropicContentBlockType = "code_execution_tool_result"
	AnthropicContentBlockTypeBashCodeExecutionToolResult       AnthropicContentBlockType = "bash_code_execution_tool_result"
	AnthropicContentBlockTypeTextEditorCodeExecutionToolResult AnthropicContentBlockType = "text_editor_code_execution_tool_result"
	AnthropicContentBlockTypeToolSearchToolResult              AnthropicContentBlockType = "tool_search_tool_result"
	AnthropicContentBlockTypeToolSearchToolSearchResult        AnthropicContentBlockType = "tool_search_tool_search_result" // content object of a tool_search_tool_result
	AnthropicContentBlockTypeToolReference                     AnthropicContentBlockType = "tool_reference"
	AnthropicContentBlockTypeContainerUpload                   AnthropicContentBlockType = "container_upload"
	AnthropicContentBlockTypeAdvisorToolResult                 AnthropicContentBlockType = "advisor_tool_result"
	AnthropicContentBlockTypeMCPToolUse                        AnthropicContentBlockType = "mcp_tool_use"
	AnthropicContentBlockTypeMCPToolResult                     AnthropicContentBlockType = "mcp_tool_result"
	AnthropicContentBlockTypeThinking                          AnthropicContentBlockType = "thinking"
	AnthropicContentBlockTypeRedactedThinking                  AnthropicContentBlockType = "redacted_thinking"
	AnthropicContentBlockTypeCompaction                        AnthropicContentBlockType = "compaction"
	AnthropicContentBlockTypeFallback                          AnthropicContentBlockType = "fallback"      // server-side fallback boundary marker (server-side-fallback-2026-06-01)
	AnthropicContentBlockTypeToolAddition                      AnthropicContentBlockType = "tool_addition" // role:"system" only; mid-conversation-tool-changes / inline-tools betas
	AnthropicContentBlockTypeToolRemoval                       AnthropicContentBlockType = "tool_removal"  // role:"system" only; tool is always a reference

	// code_execution inner result-content discriminators (the "content" object on
	// a *_code_execution_tool_result block; ContentObj.Type carries these).
	AnthropicContentBlockTypeCodeExecutionResult                AnthropicContentBlockType = "code_execution_result"                 // legacy Python (code_execution)
	AnthropicContentBlockTypeEncryptedCodeExecutionResult       AnthropicContentBlockType = "encrypted_code_execution_result"       // code_execution with encrypted stdout
	AnthropicContentBlockTypeBashCodeExecutionResult            AnthropicContentBlockType = "bash_code_execution_result"            // bash_code_execution
	AnthropicContentBlockTypeTextEditorCodeExecutionResult      AnthropicContentBlockType = "text_editor_code_execution_result"     // text_editor_code_execution
	AnthropicContentBlockTypeCodeExecutionToolResultError       AnthropicContentBlockType = "code_execution_tool_result_error"      // legacy Python error
	AnthropicContentBlockTypeBashCodeExecutionToolResultError   AnthropicContentBlockType = "bash_code_execution_tool_result_error" // bash error
	AnthropicContentBlockTypeTextEditorCodeExecutionResultError AnthropicContentBlockType = "text_editor_code_execution_tool_result_error"
	// code_execution file-output blocks (inside a result's "content" array; carry file_id).
	AnthropicContentBlockTypeCodeExecutionOutput     AnthropicContentBlockType = "code_execution_output"      // legacy Python output file
	AnthropicContentBlockTypeBashCodeExecutionOutput AnthropicContentBlockType = "bash_code_execution_output" // bash output file
)

// AnthropicToolCallerType identifies which agentic caller produced a tool
// invocation. Appears on tool_use, server_tool_use, and every *_tool_result
// block per Anthropic docs.
// Source: https://platform.claude.com/docs/en/api/beta/messages/create
type AnthropicToolCallerType string

const (
	AnthropicToolCallerTypeDirect                AnthropicToolCallerType = "direct"
	AnthropicToolCallerTypeCodeExecution20250825 AnthropicToolCallerType = "code_execution_20250825"
	AnthropicToolCallerTypeCodeExecution20260120 AnthropicToolCallerType = "code_execution_20260120"
)

// AnthropicToolCaller represents the "caller" union on tool-use and
// tool-result blocks. For the two code-execution variants, ToolID is required
// and identifies the upstream server tool that invoked the nested tool.
type AnthropicToolCaller struct {
	Type   AnthropicToolCallerType `json:"type"`
	ToolID *string                 `json:"tool_id,omitempty"` // Required for code_execution_* caller types
}

// AnthropicContentBlock represents content in Anthropic message format.
// This is a fat struct: every optional field here is used by at least one
// block type. Consult Anthropic's content-block docs before adding a field
// so we reuse existing ones where semantics align.
type AnthropicContentBlock struct {
	Type             AnthropicContentBlockType `json:"type"`                        // Discriminator
	Text             *string                   `json:"text,omitempty"`              // text block; also "advisor_result" variant
	Thinking         *string                   `json:"thinking,omitempty"`          // thinking block
	Signature        *string                   `json:"signature,omitempty"`         // thinking block signature
	Data             *string                   `json:"data,omitempty"`              // redacted_thinking encrypted data (no signature)
	ToolUseID        *string                   `json:"tool_use_id,omitempty"`       // tool_result, *_tool_result blocks
	ID               *string                   `json:"id,omitempty"`                // tool_use, server_tool_use, mcp_tool_use
	Name             *string                   `json:"name,omitempty"`              // tool_use, server_tool_use; also reused for tool_reference's tool_name via ToolName
	Input            json.RawMessage           `json:"input,omitempty"`             // tool_use / server_tool_use (json.RawMessage preserves key ordering for prompt caching)
	ServerName       *string                   `json:"server_name,omitempty"`       // mcp_tool_use
	Content          *AnthropicContent         `json:"content,omitempty"`           // tool_result, *_tool_result; inner structured content or string
	IsError          *bool                     `json:"is_error,omitempty"`          // tool_result, *_tool_result
	Source           *AnthropicBlockSource     `json:"source,omitempty"`            // image, document (SourceObj) or search_result (SourceStr) — union type
	CacheControl     *schemas.CacheControl     `json:"cache_control,omitempty"`     // any block
	Citations        *AnthropicCitations       `json:"citations,omitempty"`         // text, document, search_result (request config) or response citations array
	Context          *string                   `json:"context,omitempty"`           // document
	Title            *string                   `json:"title,omitempty"`             // document, search_result, web_search_result
	URL              *string                   `json:"url,omitempty"`               // web_search_result, web_fetch_result
	EncryptedContent *string                   `json:"encrypted_content,omitempty"` // web_search_result, advisor_redacted_result, compaction
	PageAge          *string                   `json:"page_age,omitempty"`          // web_search_result
	ErrorCode        *string                   `json:"error_code,omitempty"`        // any *_tool_result_error variant
	StopReason       *string                   `json:"stop_reason,omitempty"`       // advisor_result / advisor_redacted_result inner block; present when advisor tool max_tokens is set
	Caller           *AnthropicToolCaller      `json:"caller,omitempty"`            // tool_use, server_tool_use, every *_tool_result block
	// ToolsetName names the client toolset a member call belongs to ("computer").
	// It must appear on both halves of a pair or neither: a tool_result answering
	// a member tool_use without it, or carrying it when the tool_use does not, is
	// a 400. Set on tool_use and tool_result only.
	ToolsetName *string `json:"toolset_name,omitempty"`

	// search_result block: the API uses the literal key "source" with a plain
	// string value, which collides with the existing Source *AnthropicSource
	// field (object form, used by image/document). Supporting both requires
	// either (a) a string-or-object union type for Source, or (b) full custom
	// Marshal/Unmarshal on AnthropicContentBlock. Deferred until we decide the
	// representation — search_result block enum is present above but its
	// source string has no typed slot yet. Callers needing it can use
	// ExtraParams pass-through on the request side in the meantime.

	// code_execution_tool_result / bash_code_execution_tool_result result-variant fields
	Stdout          *string `json:"stdout,omitempty"`
	Stderr          *string `json:"stderr,omitempty"`
	ReturnCode      *int    `json:"return_code,omitempty"`
	EncryptedStdout *string `json:"encrypted_stdout,omitempty"`

	// text_editor_code_execution_tool_result variants
	FileType     *string  `json:"file_type,omitempty"`      // view_result: "text"|"image"|"pdf"
	StartLine    *int     `json:"start_line,omitempty"`     // view_result
	NumLines     *int     `json:"num_lines,omitempty"`      // view_result
	TotalLines   *int     `json:"total_lines,omitempty"`    // view_result
	IsFileUpdate *bool    `json:"is_file_update,omitempty"` // create_result
	OldStart     *int     `json:"old_start,omitempty"`      // str_replace_result
	OldLines     *int     `json:"old_lines,omitempty"`      // str_replace_result
	NewStart     *int     `json:"new_start,omitempty"`      // str_replace_result
	NewLines     *int     `json:"new_lines,omitempty"`      // str_replace_result
	Lines        []string `json:"lines,omitempty"`          // str_replace_result
	ErrorMessage *string  `json:"error_message,omitempty"`  // text_editor error variant

	// tool_search_tool_result success variant
	ToolReferences []AnthropicContentBlock `json:"tool_references,omitempty"` // tool_search_tool_search_result (array of tool_reference blocks)

	// tool_reference block — tool_name field on the block itself
	ToolName *string `json:"tool_name,omitempty"`

	// container_upload block + web_fetch_result inner file_id reference
	FileID *string `json:"file_id,omitempty"`

	// web_fetch_tool_result / web_fetch_result inner retrieval timestamp
	RetrievedAt *string `json:"retrieved_at,omitempty"`

	// fallback block — the model boundary at a server-side fallback handoff
	From    *AnthropicFallbackModel   `json:"from,omitempty"`    // declining model
	To      *AnthropicFallbackModel   `json:"to,omitempty"`      // model that continues
	Trigger *AnthropicFallbackTrigger `json:"trigger,omitempty"` // why the handoff happened

	// tool_addition / tool_removal block — the tool named or defined
	Tool *AnthropicToolChangeTarget `json:"tool,omitempty"`
	// compaction block — server-recorded tool_addition / tool_removal entries of the compacted range, replayed verbatim
	ToolChanges []AnthropicContentBlock `json:"tool_changes,omitempty"`
}

// AnthropicToolChangeTarget is the `tool` field of a tool_addition / tool_removal block, a
// discriminated union on Type: tool_reference (Name), mcp_tool_reference (ServerName, Name),
// mcp_toolset_reference (ServerName), tool_definition (Definition, any tools[] entry).
// https://platform.claude.com/docs/en/build-with-claude/mid-conversation-system-messages
type AnthropicToolChangeTarget struct {
	Type       string         `json:"type"`
	Name       *string        `json:"name,omitempty"`
	ServerName *string        `json:"server_name,omitempty"`
	Definition *AnthropicTool `json:"definition,omitempty"`
}

const (
	AnthropicToolChangeTargetTypeToolReference       = "tool_reference"
	AnthropicToolChangeTargetTypeMCPToolReference    = "mcp_tool_reference"
	AnthropicToolChangeTargetTypeMCPToolsetReference = "mcp_toolset_reference"
	AnthropicToolChangeTargetTypeToolDefinition      = "tool_definition"
)

// DiscoveredToolReferences returns the tool_reference blocks a
// tool_search_tool_result carries, accepting both shapes the payload arrives in.
//
// Anthropic nests them one level down, inside a tool_search_tool_search_result
// "content" object:
//
//	{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_...",
//	 "content":{"type":"tool_search_tool_search_result",
//	            "tool_references":[{"type":"tool_reference","tool_name":"..."}]}}
//
// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
//
// ToolReferences is declared flat, so live traffic never populates it:
// AnthropicContent.UnmarshalJSON's single-object fallback parks the inner object in
// Content.ContentBlocks, one level below where every reader was looking. Bifrost's
// own rebuild (anthropicToolSearchResultBlock) nests it in Content.ContentObj; the
// flat field is still honoured first for older payloads. The error variant
// (tool_search_tool_result_error) legitimately carries none and yields nil.
func (b *AnthropicContentBlock) DiscoveredToolReferences() []AnthropicContentBlock {
	if b == nil {
		return nil
	}
	if len(b.ToolReferences) > 0 {
		return b.ToolReferences
	}
	if b.Content == nil {
		return nil
	}
	if b.Content.ContentObj != nil && len(b.Content.ContentObj.ToolReferences) > 0 {
		return b.Content.ContentObj.ToolReferences
	}
	for _, inner := range b.Content.ContentBlocks {
		if len(inner.ToolReferences) > 0 {
			return inner.ToolReferences
		}
	}
	return nil
}

// AnthropicFallbackModel is the {model} object on a fallback content block's from/to fields.
type AnthropicFallbackModel struct {
	Model string `json:"model"`
}

// AnthropicFallbackTrigger is the {type, category} object on a fallback content
// block, naming why the declining model handed off. Category mirrors
// AnthropicStopDetails.Category ("cyber", "bio", ...) and is absent when the
// decline maps to no named category. Undocumented on the fallbacks page but
// present on live responses.
type AnthropicFallbackTrigger struct {
	Type     string  `json:"type"`
	Category *string `json:"category,omitempty"`
}

// AnthropicStopDetails explains a "refusal" stop_reason. Category and Explanation
// are null when the refusal maps to no named category; RecommendedModel names a
// model to retry directly when a fallback attempt was skipped (rate limit/overload).
type AnthropicStopDetails struct {
	Type             string  `json:"type"`
	Category         *string `json:"category,omitempty"`
	Explanation      *string `json:"explanation,omitempty"`
	RecommendedModel *string `json:"recommended_model,omitempty"`
	// FallbackCreditToken is the one-time credit redeemable on a manual retry
	// (fallback-credit beta). Null when no credit was minted for this refusal.
	FallbackCreditToken *string `json:"fallback_credit_token,omitempty"`
	// FallbackHasPrefillClaim selects the retry body shape: true means append an
	// assistant message echoing the refused content, false means resend unchanged.
	// Absent (not false) on AWS/Google/Microsoft while the field rolls out, which
	// callers must read as "unknown" and try the append shape first.
	FallbackHasPrefillClaim *bool `json:"fallback_has_prefill_claim,omitempty"`
}

// AnthropicSource represents image or document source in Anthropic format.
//
// Per docs (https://platform.claude.com/docs/en/api/messages/create) the
// documented type values and their carrying fields are:
//   - "base64"         → MediaType + Data
//   - "url"            → URL
//   - "text"           → MediaType ("text/plain") + Data
//   - "content_block"  → Content (nested string OR array of inner blocks);
//     recursive ContentBlockSource used inside DocumentBlockParam
//   - "file"           → FileID (requires files-api-2025-04-14 beta)
//
// The struct is a superset — only the fields relevant to Type should be set
// at a time.
type AnthropicSource struct {
	Type      string          `json:"type"`                 // "base64" | "url" | "text" | "content" | "content_block" (alias) | "file"
	MediaType *string         `json:"media_type,omitempty"` // "image/jpeg", "image/png", "application/pdf", etc.
	Data      *string         `json:"data,omitempty"`       // Base64-encoded data (base64 type) or text payload (text type)
	URL       *string         `json:"url,omitempty"`        // URL (url type)
	FileID    *string         `json:"file_id,omitempty"`    // File ID (file type; requires files-api-2025-04-14 beta)
	Content   json.RawMessage `json:"content,omitempty"`    // For content_block type: nested content — string OR array of inner blocks (TextBlockParam / ImageBlockParam). json.RawMessage preserves exact bytes for prompt caching.
}

// AnthropicBlockSource is the union "source" field on a content block.
//
// Anthropic's API uses the literal JSON key "source" for two incompatible
// shapes depending on which block the key appears on:
//
//   - On `image` / `document` blocks: an OBJECT describing the source
//     (type + media_type + data/url/file_id). Modeled by AnthropicSource.
//   - On `search_result` blocks: a plain STRING identifier (URL/path).
//
// This union wrapper lets AnthropicContentBlock carry either shape under
// the single "source" JSON key.
//
// Docs:
//   - https://platform.claude.com/docs/en/api/messages/create (ImageBlockParam, DocumentBlockParam)
//   - https://platform.claude.com/docs/en/api/beta/messages/create (SearchResultBlockParam)
type AnthropicBlockSource struct {
	SourceStr *string          // search_result: plain string (URL, path, identifier)
	SourceObj *AnthropicSource // image / document: object form
}

// MarshalJSON emits either the string or the object form directly (unwrapped).
// Matches the union-type idiom used by AnthropicCitations, AnthropicContainer,
// and CompactManagementEditTypeAndValue.
func (s AnthropicBlockSource) MarshalJSON() ([]byte, error) {
	if s.SourceStr != nil && s.SourceObj != nil {
		return nil, fmt.Errorf("both SourceStr and SourceObj are set; only one should be non-nil")
	}
	if s.SourceStr != nil {
		return providerUtils.MarshalSorted(*s.SourceStr)
	}
	if s.SourceObj != nil {
		return providerUtils.MarshalSorted(s.SourceObj)
	}
	return providerUtils.MarshalSorted(nil)
}

// UnmarshalJSON decodes either the string or the object form into the union.
// Matches AnthropicCitations.UnmarshalJSON: sonic-decode into each variant,
// first success wins.
// UnmarshalJSON decodes either the string form (search_result blocks) or the
// object form (image/document blocks) into the union. Clears the inactive
// arm on each success so a reused struct never ends up with both fields
// populated (which MarshalJSON rejects). Explicitly handles JSON null.
func (s *AnthropicBlockSource) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		s.SourceStr = nil
		s.SourceObj = nil
		return nil
	}
	var str string
	if err := sonic.Unmarshal(data, &str); err == nil {
		s.SourceStr = &str
		s.SourceObj = nil
		return nil
	}
	var obj AnthropicSource
	if err := sonic.Unmarshal(data, &obj); err == nil {
		s.SourceStr = nil
		s.SourceObj = &obj
		return nil
	}
	return fmt.Errorf("source field is neither a string nor an AnthropicSource object")
}

type AnthropicCitationType string

const (
	AnthropicCitationTypeCharLocation            AnthropicCitationType = "char_location"
	AnthropicCitationTypePageLocation            AnthropicCitationType = "page_location"
	AnthropicCitationTypeContentBlockLocation    AnthropicCitationType = "content_block_location"
	AnthropicCitationTypeWebSearchResultLocation AnthropicCitationType = "web_search_result_location"
	AnthropicCitationTypeSearchResultLocation    AnthropicCitationType = "search_result_location"
)

// AnthropicTextCitation represents a single citation in a response
// Supports multiple citation types: char_location, page_location, content_block_location,
// web_search_result_location, and search_result_location
type AnthropicTextCitation struct {
	Type      AnthropicCitationType `json:"type"` // "char_location", "page_location", "content_block_location", "web_search_result_location", "search_result_location"
	CitedText string                `json:"cited_text"`

	// File ID char_location, page_location, content_block_location
	FileID *string `json:"file_id,omitempty"`
	// Common fields for document-based citations
	DocumentIndex *int    `json:"document_index,omitempty"`
	DocumentTitle *string `json:"document_title,omitempty"`

	// Character location fields (type: "char_location")
	StartCharIndex *int `json:"start_char_index,omitempty"`
	EndCharIndex   *int `json:"end_char_index,omitempty"`

	// Page location fields (type: "page_location")
	StartPageNumber *int `json:"start_page_number,omitempty"`
	EndPageNumber   *int `json:"end_page_number,omitempty"`

	// Content block location fields (type: "content_block_location" or "search_result_location")
	StartBlockIndex *int `json:"start_block_index,omitempty"`
	EndBlockIndex   *int `json:"end_block_index,omitempty"`

	// Web search result fields (type: "web_search_result_location")
	EncryptedIndex *string `json:"encrypted_index,omitempty"`
	Title          *string `json:"title,omitempty"`
	URL            *string `json:"url,omitempty"`

	// Search result location fields (type: "search_result_location")
	SearchResultIndex *int    `json:"search_result_index,omitempty"`
	Source            *string `json:"source,omitempty"`
}

// AnthropicCitations can represent either:
// - Request: {enabled: true}
// - Response: [{type: "...", cited_text: "...", ...}]
type AnthropicCitations struct {
	// For requests (document configuration)
	Config *schemas.Citations
	// For responses (array of citations)
	TextCitations []AnthropicTextCitation
}

// MarshalJSON implements the json.Marshaler interface
func (ac *AnthropicCitations) MarshalJSON() ([]byte, error) {
	if len(ac.TextCitations) == 0 {
		ac.TextCitations = nil
	}
	if ac.Config != nil && ac.TextCitations != nil {
		return nil, fmt.Errorf("both Config and TextCitations are set; only one should be non-nil")
	}

	if ac.Config != nil {
		return providerUtils.MarshalSorted(ac.Config)
	}
	if ac.TextCitations != nil {
		return providerUtils.MarshalSorted(ac.TextCitations)
	}
	return providerUtils.MarshalSorted(nil)
}

// UnmarshalJSON implements the json.Unmarshaler interface
func (ac *AnthropicCitations) UnmarshalJSON(data []byte) error {
	// Try to unmarshal as array of citations
	var textCitations []AnthropicTextCitation
	if err := sonic.Unmarshal(data, &textCitations); err == nil {
		ac.Config = nil
		ac.TextCitations = textCitations
		return nil
	}

	// Try to unmarshal as config object first
	var config schemas.Citations
	if err := sonic.Unmarshal(data, &config); err == nil {
		ac.TextCitations = nil
		ac.Config = &config
		return nil
	}

	return fmt.Errorf("citations field is neither a config object nor an array of citations")
}

// AnthropicImageContent represents image content in Anthropic format
type AnthropicImageContent struct {
	Type      schemas.ImageContentType `json:"type"`
	URL       string                   `json:"url"`
	MediaType string                   `json:"media_type,omitempty"`
}

type AnthropicToolType string

const (
	AnthropicToolTypeCustom             AnthropicToolType = "custom"
	AnthropicToolTypeBash20241022       AnthropicToolType = "bash_20241022" // computer-use-2024-10-22 beta
	AnthropicToolTypeBash20250124       AnthropicToolType = "bash_20250124"
	AnthropicToolTypeComputer20241022   AnthropicToolType = "computer_20241022" // computer-use-2024-10-22 beta
	AnthropicToolTypeComputer20250124   AnthropicToolType = "computer_20250124"
	AnthropicToolTypeComputer20251124   AnthropicToolType = "computer_20251124" // for claude-opus-4.5, claude-opus-4.6, claude-sonnet-4.6
	AnthropicToolTypeTextEditor20250124 AnthropicToolType = "text_editor_20250124"
	AnthropicToolTypeTextEditor20250429 AnthropicToolType = "text_editor_20250429"
	AnthropicToolTypeTextEditor20250728 AnthropicToolType = "text_editor_20250728"

	// Client toolsets. A toolset entry carries no name and no display_* fields —
	// its members are fixed by the dated type — and every call comes back under a
	// member name ("screenshot", "left_click") tagged with toolset_name.
	AnthropicToolTypeComputerToolset20260801 AnthropicToolType = "computer_toolset_20260801"
	AnthropicToolTypeBrowserToolset20260801  AnthropicToolType = "browser_toolset_20260801"

	// Code execution
	AnthropicToolTypeCodeExecution20250522 AnthropicToolType = "code_execution_20250522" // Legacy Python-only
	AnthropicToolTypeCodeExecution         AnthropicToolType = "code_execution_20250825"
	AnthropicToolTypeCodeExecution20260120 AnthropicToolType = "code_execution_20260120" // Programmatic tool calling
	AnthropicToolTypeCodeExecution20260521 AnthropicToolType = "code_execution_20260521" // _20260120 runtime + disclosed per-cell time limit

	// Web search
	AnthropicToolTypeWebSearch20250305 AnthropicToolType = "web_search_20250305"
	AnthropicToolTypeWebSearch20260209 AnthropicToolType = "web_search_20260209" // Dynamic filtering (Opus 4.6 / Sonnet 4.6) - auto injects code_execution

	// Web fetch
	AnthropicToolTypeWebFetch20250910 AnthropicToolType = "web_fetch_20250910"
	AnthropicToolTypeWebFetch20260209 AnthropicToolType = "web_fetch_20260209" // Dynamic filtering
	AnthropicToolTypeWebFetch20260309 AnthropicToolType = "web_fetch_20260309"
	AnthropicToolTypeWebFetch20260318 AnthropicToolType = "web_fetch_20260318"

	// Memory (client-side)
	AnthropicToolTypeMemory20250818 AnthropicToolType = "memory_20250818"

	// Tool search (client-side, for defer_loading)
	AnthropicToolTypeToolSearchBM25          AnthropicToolType = "tool_search_tool_bm25"
	AnthropicToolTypeToolSearchBM2520251119  AnthropicToolType = "tool_search_tool_bm25_20251119"
	AnthropicToolTypeToolSearchRegex         AnthropicToolType = "tool_search_tool_regex"
	AnthropicToolTypeToolSearchRegex20251119 AnthropicToolType = "tool_search_tool_regex_20251119"

	// Advisor server tool — pairs the executor model with a higher-intelligence
	// advisor model mid-generation. Anthropic API only; requires the
	// advisor-tool-2026-03-01 beta header.
	AnthropicToolTypeAdvisor20260301 AnthropicToolType = "advisor_20260301"
)

type AnthropicToolName string

const (
	AnthropicToolNameComputer   AnthropicToolName = "computer"
	AnthropicToolNameWebSearch  AnthropicToolName = "web_search"
	AnthropicToolNameWebFetch   AnthropicToolName = "web_fetch"
	AnthropicToolNameBash       AnthropicToolName = "bash"
	AnthropicToolNameTextEditor AnthropicToolName = "str_replace_based_edit_tool"
	// AnthropicToolNameTextEditorLegacy is the name required for text_editor_20250124
	// and text_editor_20250429. Newer text_editor_20250728+ use AnthropicToolNameTextEditor.
	AnthropicToolNameTextEditorLegacy AnthropicToolName = "str_replace_editor"
	AnthropicToolNameCodeExecution    AnthropicToolName = "code_execution"
	// Sub-tools surfaced by code_execution_20250825+: bash command execution and
	// file view/create/edit. They share the code_execution tool definition.
	AnthropicToolNameBashCodeExecution       AnthropicToolName = "bash_code_execution"
	AnthropicToolNameTextEditorCodeExecution AnthropicToolName = "text_editor_code_execution"
	AnthropicToolNameMemory                  AnthropicToolName = "memory"
	AnthropicToolNameToolSearchBM25          AnthropicToolName = "tool_search_tool_bm25"
	AnthropicToolNameToolSearchRegex         AnthropicToolName = "tool_search_tool_regex"
	AnthropicToolNameAdvisor                 AnthropicToolName = "advisor"
)

type AnthropicToolComputerUse struct {
	DisplayWidthPx  *int  `json:"display_width_px,omitempty"`
	DisplayHeightPx *int  `json:"display_height_px,omitempty"`
	DisplayNumber   *int  `json:"display_number,omitempty"`
	EnableZoom      *bool `json:"enable_zoom,omitempty"` // for computer tool computer_20251124 only
}

type AnthropicToolWebSearchUserLocation struct {
	Type     *string `json:"type,omitempty"` // "approximate"
	City     *string `json:"city,omitempty"`
	Region   *string `json:"region,omitempty"`
	Country  *string `json:"country,omitempty"`
	Timezone *string `json:"timezone,omitempty"`
}

type AnthropicToolWebSearch struct {
	MaxUses        *int                                `json:"max_uses,omitempty"`
	AllowedDomains []string                            `json:"allowed_domains,omitempty"`
	BlockedDomains []string                            `json:"blocked_domains,omitempty"`
	UserLocation   *AnthropicToolWebSearchUserLocation `json:"user_location,omitempty"`
}

type AnthropicToolWebFetch struct {
	MaxUses           *int                `json:"max_uses,omitempty"`
	AllowedDomains    []string            `json:"allowed_domains,omitempty"`
	BlockedDomains    []string            `json:"blocked_domains,omitempty"`
	MaxContentTokens  *int                `json:"max_content_tokens,omitempty"`
	Citations         *AnthropicCitations `json:"citations,omitempty"`          // {enabled: bool} — toggles citation emission on fetched documents
	UseCache          *bool               `json:"use_cache,omitempty"`          // web_fetch_20260309+ only — enables server-side page cache
	ResponseInclusion *string             `json:"response_inclusion,omitempty"` // web_fetch_20260318+ only — "full" | "excluded"
}

// AnthropicToolTextEditor holds fields specific to the text_editor tool
// variants. Only text_editor_20250728 (and later) honours max_characters
// as a view-truncation cap.
type AnthropicToolTextEditor struct {
	MaxCharacters *int `json:"max_characters,omitempty"` // text_editor_20250728+ only
}

// AnthropicToolAdvisorCaching toggles advisor-side prompt caching across calls
// within a conversation. Not a breakpoint marker — an on/off switch.
type AnthropicToolAdvisorCaching struct {
	Type string `json:"type"`          // "ephemeral"
	TTL  string `json:"ttl,omitempty"` // "5m" | "1h"
}

// AnthropicToolAdvisor holds fields specific to the advisor_20260301 server
// tool. Anthropic API only; requires the advisor-tool-2026-03-01 beta header.
type AnthropicToolAdvisor struct {
	Model     string                       `json:"model,omitempty"`      // advisor model id (required by Anthropic; must form a valid executor/advisor pair)
	MaxUses   *int                         `json:"max_uses,omitempty"`   // per-request cap on advisor calls
	MaxTokens *int                         `json:"max_tokens,omitempty"` // caps advisor output (thinking + text) per call; minimum 1024
	Caching   *AnthropicToolAdvisorCaching `json:"caching,omitempty"`    // advisor-side prompt caching toggle
}

// AnthropicToolInputExample represents an input example for a tool (beta feature)
type AnthropicToolInputExample struct {
	Input       json.RawMessage `json:"input"`
	Description *string         `json:"description,omitempty"`
}

// AnthropicTool represents a tool in Anthropic format
type AnthropicTool struct {
	// Name is omitted when empty: a toolset entry rejects it outright ("name is
	// not accepted on a toolset entry"), and every other tool always sets one.
	Name                string                          `json:"name,omitempty"`
	Type                *AnthropicToolType              `json:"type,omitempty"`
	Description         *string                         `json:"description,omitempty"`
	InputSchema         *schemas.ToolFunctionParameters `json:"input_schema,omitempty"`
	CacheControl        *schemas.CacheControl           `json:"cache_control,omitempty"`
	DeferLoading        *bool                           `json:"defer_loading,omitempty"`         // Beta: defer loading of tool definition
	Strict              *bool                           `json:"strict,omitempty"`                // Whether to enforce strict parameter validation
	AllowedCallers      []string                        `json:"allowed_callers,omitempty"`       // Beta: which callers can use this tool
	InputExamples       []AnthropicToolInputExample     `json:"input_examples,omitempty"`        // Beta: example inputs for the tool
	EagerInputStreaming *bool                           `json:"eager_input_streaming,omitempty"` // Custom tools only; beta fine-grained-tool-streaming-2025-05-14

	*AnthropicToolComputerUse
	*AnthropicToolWebSearch
	*AnthropicToolWebFetch
	*AnthropicToolTextEditor
	*AnthropicToolAdvisor

	// MCP toolset (mcp-client-2025-11-20 format) — embedded when Type is nil and MCPToolset is set
	MCPToolset *AnthropicMCPToolsetTool `json:"-"` // Serialized via custom MarshalJSON
}

// MarshalJSON implements custom JSON marshaling for AnthropicTool.
// When MCPToolset is set, serializes as an mcp_toolset tool instead of a regular tool.
func (t AnthropicTool) MarshalJSON() ([]byte, error) {
	if t.MCPToolset != nil {
		return providerUtils.MarshalSorted(t.MCPToolset)
	}
	// Use an alias to avoid infinite recursion
	type Alias AnthropicTool
	data, err := providerUtils.MarshalSorted((Alias)(t))
	if err != nil {
		return nil, err
	}
	// max_uses (web_search/web_fetch/advisor) and allowed_domains/blocked_domains
	// (web_search/web_fetch) share JSON tags across the anonymously-embedded
	// variant structs, so the encoder drops them. Re-inject from the active
	// variant in a fixed order — deterministic, which is all the prompt-cache
	// prefix needs (see InputSchema.Normalized()).
	maxUses, allowed, blocked := t.sharedServerToolFields()
	if maxUses != nil {
		if data, err = sjson.SetBytes(data, "max_uses", *maxUses); err != nil {
			return nil, err
		}
	}
	if len(allowed) > 0 {
		if data, err = sjson.SetBytes(data, "allowed_domains", allowed); err != nil {
			return nil, err
		}
	}
	if len(blocked) > 0 {
		if data, err = sjson.SetBytes(data, "blocked_domains", blocked); err != nil {
			return nil, err
		}
	}
	return data, nil
}

// sharedServerToolFields returns the max_uses/allowed_domains/blocked_domains of
// whichever server-tool variant is active. These share JSON tags across the
// embedded variant structs and are (un)marshaled explicitly by AnthropicTool.
func (t AnthropicTool) sharedServerToolFields() (maxUses *int, allowed, blocked []string) {
	switch {
	case t.AnthropicToolWebSearch != nil:
		return t.AnthropicToolWebSearch.MaxUses, t.AnthropicToolWebSearch.AllowedDomains, t.AnthropicToolWebSearch.BlockedDomains
	case t.AnthropicToolWebFetch != nil:
		return t.AnthropicToolWebFetch.MaxUses, t.AnthropicToolWebFetch.AllowedDomains, t.AnthropicToolWebFetch.BlockedDomains
	case t.AnthropicToolAdvisor != nil:
		return t.AnthropicToolAdvisor.MaxUses, nil, nil
	}
	return nil, nil, nil
}

// UnmarshalJSON implements custom JSON unmarshaling for AnthropicTool.
// Detects "type": "mcp_toolset" entries and populates the MCPToolset field,
// which would otherwise be skipped due to the json:"-" tag.
func (t *AnthropicTool) UnmarshalJSON(data []byte) error {
	// Peek at the type field to detect mcp_toolset entries
	var peek struct {
		Type string `json:"type"`
	}
	if err := sonic.Unmarshal(data, &peek); err == nil && peek.Type == "mcp_toolset" {
		var toolset AnthropicMCPToolsetTool
		if err := sonic.Unmarshal(data, &toolset); err != nil {
			return err
		}
		t.MCPToolset = &toolset
		return nil
	}
	// Default unmarshaling for all other tool types
	type Alias AnthropicTool
	if err := sonic.Unmarshal(data, (*Alias)(t)); err != nil {
		return err
	}
	// The embedded variant structs share these JSON tags, so the decoder drops
	// them. Re-read and route them into the active variant by tool type.
	var shared struct {
		MaxUses        *int     `json:"max_uses"`
		AllowedDomains []string `json:"allowed_domains"`
		BlockedDomains []string `json:"blocked_domains"`
	}
	if err := sonic.Unmarshal(data, &shared); err != nil {
		return err
	}
	t.applySharedServerToolFields(shared.MaxUses, shared.AllowedDomains, shared.BlockedDomains)
	return nil
}

// applySharedServerToolFields routes the shared (collision-dropped)
// max_uses/allowed_domains/blocked_domains into the embedded variant struct that
// matches the tool type, allocating it if the default decode left it nil.
func (t *AnthropicTool) applySharedServerToolFields(maxUses *int, allowed, blocked []string) {
	if t.Type == nil || (maxUses == nil && allowed == nil && blocked == nil) {
		return
	}
	switch typeStr := string(*t.Type); {
	case strings.HasPrefix(typeStr, "web_search"):
		if t.AnthropicToolWebSearch == nil {
			t.AnthropicToolWebSearch = &AnthropicToolWebSearch{}
		}
		t.AnthropicToolWebSearch.MaxUses = maxUses
		t.AnthropicToolWebSearch.AllowedDomains = allowed
		t.AnthropicToolWebSearch.BlockedDomains = blocked
	case strings.HasPrefix(typeStr, "web_fetch"):
		if t.AnthropicToolWebFetch == nil {
			t.AnthropicToolWebFetch = &AnthropicToolWebFetch{}
		}
		t.AnthropicToolWebFetch.MaxUses = maxUses
		t.AnthropicToolWebFetch.AllowedDomains = allowed
		t.AnthropicToolWebFetch.BlockedDomains = blocked
	case strings.HasPrefix(typeStr, "advisor"):
		if t.AnthropicToolAdvisor == nil {
			t.AnthropicToolAdvisor = &AnthropicToolAdvisor{}
		}
		t.AnthropicToolAdvisor.MaxUses = maxUses
	}
}

// AnthropicToolChoice represents tool choice in Anthropic format
type AnthropicToolChoice struct {
	Type                   string `json:"type"`                                // "auto", "any", "tool", "none"
	Name                   string `json:"name,omitempty"`                      // For type "tool"
	DisableParallelToolUse *bool  `json:"disable_parallel_tool_use,omitempty"` // Whether to disable parallel tool use
}

// AnthropicToolContent represents content within tool result blocks
type AnthropicToolContent struct {
	Type             string  `json:"type"`
	Title            string  `json:"title,omitempty"`
	URL              string  `json:"url,omitempty"`
	EncryptedContent string  `json:"encrypted_content,omitempty"`
	PageAge          *string `json:"page_age,omitempty"`
}

// AnthropicMCPServer represents an MCP server definition (deprecated mcp-client-2025-04-04 format).
// Kept for backward-compatible response parsing.
type AnthropicMCPServer struct {
	Type               string                  `json:"type"`
	URL                string                  `json:"url"`
	Name               string                  `json:"name"`
	AuthorizationToken *string                 `json:"authorization_token,omitempty"`
	ToolConfiguration  *AnthropicMCPToolConfig `json:"tool_configuration,omitempty"` // Deprecated: use AnthropicMCPToolsetTool in tools[] instead
}

type AnthropicMCPToolConfig struct {
	Enabled      bool     `json:"enabled"`
	AllowedTools []string `json:"allowed_tools,omitempty"`
}

// AnthropicMCPServerV2 represents a simplified MCP server for mcp-client-2025-11-20 format.
// Tool configuration is now in AnthropicMCPToolsetTool in the tools[] array.
type AnthropicMCPServerV2 struct {
	Type               string  `json:"type"`                          // "url"
	URL                string  `json:"url"`                           // Server endpoint (must be https://)
	Name               string  `json:"name"`                          // Unique server name
	AuthorizationToken *string `json:"authorization_token,omitempty"` // OAuth token
}

// AnthropicMCPToolsetTool represents the new mcp_toolset tool type (mcp-client-2025-11-20).
// Lives in the tools[] array and references an MCP server by name.
type AnthropicMCPToolsetTool struct {
	Type          string                                `json:"type"`            // "mcp_toolset"
	MCPServerName string                                `json:"mcp_server_name"` // Must match a server in mcp_servers[]
	DefaultConfig *AnthropicMCPToolsetConfig            `json:"default_config,omitempty"`
	Configs       map[string]*AnthropicMCPToolsetConfig `json:"configs,omitempty"`
	CacheControl  *schemas.CacheControl                 `json:"cache_control,omitempty"`
}

// AnthropicMCPToolsetConfig configures individual MCP tools or provides defaults.
type AnthropicMCPToolsetConfig struct {
	Enabled      *bool `json:"enabled,omitempty"`
	DeferLoading *bool `json:"defer_loading,omitempty"`
}

// ==================== RESPONSE TYPES ====================

type AnthropicStopReason string

const (
	AnthropicStopReasonEndTurn                    AnthropicStopReason = "end_turn"
	AnthropicStopReasonMaxTokens                  AnthropicStopReason = "max_tokens"
	AnthropicStopReasonStopSequence               AnthropicStopReason = "stop_sequence"
	AnthropicStopReasonToolUse                    AnthropicStopReason = "tool_use"
	AnthropicStopReasonPauseTurn                  AnthropicStopReason = "pause_turn"
	AnthropicStopReasonRefusal                    AnthropicStopReason = "refusal"
	AnthropicStopReasonModelContextWindowExceeded AnthropicStopReason = "model_context_window_exceeded"
	AnthropicStopReasonCompaction                 AnthropicStopReason = "compaction"
)

// MarshalJSON preserves Anthropic's required-null response contract for stop_reason.
func (r AnthropicStopReason) MarshalJSON() ([]byte, error) {
	if r == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(r))
}

// AnthropicResponseContainer is the "container" object returned on responses
// that used the code execution tool. The id can be passed back as the request
// "container" to reuse the sandbox across turns.
// Source: https://platform.claude.com/docs/en/agents-and-tools/tool-use/code-execution-tool
type AnthropicResponseContainer struct {
	ID        string  `json:"id"`
	ExpiresAt *string `json:"expires_at,omitempty"`
}

// AnthropicMessageResponse represents an Anthropic messages API response
type AnthropicMessageResponse struct {
	ID           string                  `json:"id"`
	Type         string                  `json:"type"`
	Role         string                  `json:"role"`
	Content      []AnthropicContentBlock `json:"content"`
	Model        string                  `json:"model"`
	StopReason   AnthropicStopReason     `json:"stop_reason"`
	StopDetails  *AnthropicStopDetails   `json:"stop_details,omitempty"` // refusal detail; null for every stop_reason other than "refusal"
	StopSequence *string                 `json:"stop_sequence"`
	Usage        *AnthropicUsage         `json:"usage,omitempty"`
	// Container is the code-execution sandbox container, present on responses that
	// used the code execution tool. Distinct from the request-side AnthropicContainer
	// union: the response form is always an object with id + expires_at.
	Container *AnthropicResponseContainer `json:"container,omitempty"`
	// Diagnostics is the cache-diagnosis response payload (cache-diagnosis-2026-04-07).
	// omitempty when absent; a present-but-null value (no divergence) is conveyed by a
	// non-nil pointer with a nil CacheMissReason — see schemas.CacheDiagnostics.
	Diagnostics *schemas.CacheDiagnostics `json:"diagnostics,omitempty"`
	// SafeguardResults carries the Claude Code auto-mode server-side classifier
	// verdicts (opaque, undocumented shape; the gateway compatibility guide requires
	// forwarding it unchanged). Present only when the request carried safeguards.
	SafeguardResults json.RawMessage `json:"safeguard_results,omitempty"`
	// InputTransformations lists the thinking blocks the API dropped or let through
	// (thinking-binding-controls-2026-08-01); an empty array means none.
	InputTransformations *[]schemas.InputTransformation `json:"input_transformations,omitempty"`

	// ExtraFields carries Bifrost's own response metadata (raw_request, raw_response,
	// routing info, latency) on this route, mirroring the extra_fields member that
	// BifrostChatResponse and BifrostResponsesResponse serialize directly.
	//
	// Anthropic's Messages schema has no such member, so this is a Bifrost extension and
	// is populated ONLY when a raw capture is actually present -- i.e. when the provider
	// config enables send_back_raw_request/response, or a request sets
	// x-bf-send-back-raw-request with allow_per_request_raw_override on. Without a
	// capture it stays nil and omitempty keeps the response byte-identical to the
	// documented Anthropic shape, so ordinary clients never see a non-conformant field.
	ExtraFields *schemas.BifrostResponseExtraFields `json:"extra_fields,omitempty"`
}

// AnthropicTextResponse represents the response structure from Anthropic's text completion API
type AnthropicTextResponse struct {
	ID         string `json:"id"`         // Unique identifier for the completion
	Type       string `json:"type"`       // Type of completion
	Completion string `json:"completion"` // Generated completion text
	Model      string `json:"model"`      // Model used for the completion
	Usage      struct {
		InputTokens  int `json:"input_tokens"`  // Number of input tokens used
		OutputTokens int `json:"output_tokens"` // Number of output tokens generated
	} `json:"usage"` // Token usage statistics
}

// AnthropicUsage represents usage information in Anthropic format
type AnthropicUsage struct {
	Type  *string `json:"type,omitempty"`
	Model *string `json:"model,omitempty"` // model that produced this (iteration) attempt; sent on usage.iterations[] for server-side fallback
	// Unlike OpenAI models, Anthropic (claude) models separately track cache creation and cache read tokens, and its not included in the input_tokens field.
	InputTokens              int                           `json:"input_tokens"`
	CacheCreationInputTokens int                           `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int                           `json:"cache_read_input_tokens"`
	CacheCreation            AnthropicUsageCacheCreation   `json:"cache_creation"`
	OutputTokens             int                           `json:"output_tokens"`
	OutputTokensDetails      *AnthropicOutputTokensDetails `json:"output_tokens_details,omitempty"` // Breakdown of output_tokens (extended thinking). Absent on non-thinking responses.
	ServerToolUse            *AnthropicServerToolUseUsage  `json:"server_tool_use,omitempty"`       // Server tool use statistics (e.g., web search)
	ServiceTier              *string                       `json:"service_tier,omitempty"`          // "standard", "priority", or "batch"
	Speed                    *string                       `json:"speed,omitempty"`                 // "fast" or "standard" — which speed was actually served (fast mode research preview)
	InferenceGeo             *string                       `json:"inference_geo,omitempty"`         // the geographic region for inference processing. If not specified, the workspace's default_inference_geo is used.
	Iterations               []AnthropicUsage              `json:"iterations,omitempty"`            // Iterations statistics

	absentPromptCounters uint8 // prompt counters to render as absent, not zero; see MarshalJSON in streamdeltausage.go
}

// AnthropicOutputTokensDetails breaks down output_tokens for extended-thinking responses.
//
// ThinkingTokens is a SUBSET of AnthropicUsage.OutputTokens, never additive: Anthropic
// documents it as "always <= output_tokens", with output_tokens remaining the inclusive,
// authoritative total used for billing. Do not add it to OutputTokens — non-reasoning
// output is OutputTokens - ThinkingTokens.
//
// Note this is the opposite convention from the input side of the same object, where
// InputTokens excludes the cache counters and must be summed with them.
//
// Observability-grade, not billing-grade: Anthropic computes it by re-tokenizing the raw
// reasoning text, so it may differ from the model's exact generation count by a few tokens.
// It reflects raw reasoning, not the shorter visible summary.
type AnthropicOutputTokensDetails struct {
	ThinkingTokens int `json:"thinking_tokens"`
}

// AnthropicUsageIterationTypeFallbackMessage marks the usage.iterations entry for
// the attempt that actually served the response after a server-side fallback
// handoff. Declining attempts appear as ordinary "message" entries.
const AnthropicUsageIterationTypeFallbackMessage = "fallback_message"

// AnthropicUsageIterationTypeCompaction marks the usage.iterations entry for the
// compaction summarization pass when context_management compaction fires.
const AnthropicUsageIterationTypeCompaction = "compaction"

// anthropicCacheCreationTotal returns the cache-write tokens a usage object bills. cache_creation is
// the 5m/1h split OF cache_creation_input_tokens, a breakdown and not an addend, so it stands in for
// the total only when the top-level counter is absent. Every Anthropic usage converter goes through
// this, so the same usage object bills the same on each route.
func anthropicCacheCreationTotal(u *AnthropicUsage) int {
	if u == nil {
		return 0
	}
	if u.CacheCreationInputTokens != 0 {
		return u.CacheCreationInputTokens
	}
	return u.CacheCreation.Ephemeral5mInputTokens + u.CacheCreation.Ephemeral1hInputTokens
}

// billableAnthropicUsage returns the usage Anthropic actually charges for billing.
// Top-level input/output/cache fields mirror the reply (message) pass only; the
// compaction pass is listed separately under usage.iterations. When iterations
// are present, fold compaction iteration token counts into the top-level fields.
// Server-side fallback iterations are not added — top-level already mirrors the
// billed serving attempt and declining attempts must not be summed. When
// iterations are absent, top-level fields are already complete.
func billableAnthropicUsage(u *AnthropicUsage) *AnthropicUsage {
	if u == nil {
		return nil
	}
	if len(u.Iterations) == 0 {
		return u
	}
	out := *u
	out.Type = nil
	out.Model = nil
	out.Iterations = nil
	if u.OutputTokensDetails != nil {
		details := *u.OutputTokensDetails
		out.OutputTokensDetails = &details
	}
	if u.ServerToolUse != nil {
		serverToolUse := *u.ServerToolUse
		out.ServerToolUse = &serverToolUse
	}
	for i := range u.Iterations {
		it := &u.Iterations[i]
		if it.Type == nil || *it.Type != AnthropicUsageIterationTypeCompaction {
			continue
		}
		addAnthropicUsageTokenFields(&out, it)
	}
	return &out
}

func addAnthropicUsageTokenFields(dst, src *AnthropicUsage) {
	if dst == nil || src == nil {
		return
	}
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.CacheReadInputTokens += src.CacheReadInputTokens
	dst.CacheCreationInputTokens += src.CacheCreationInputTokens
	dst.CacheCreation.Ephemeral5mInputTokens += src.CacheCreation.Ephemeral5mInputTokens
	dst.CacheCreation.Ephemeral1hInputTokens += src.CacheCreation.Ephemeral1hInputTokens
	if src.OutputTokensDetails != nil && src.OutputTokensDetails.ThinkingTokens > 0 {
		if dst.OutputTokensDetails == nil {
			dst.OutputTokensDetails = &AnthropicOutputTokensDetails{}
		}
		if src.OutputTokensDetails.ThinkingTokens > dst.OutputTokensDetails.ThinkingTokens {
			dst.OutputTokensDetails.ThinkingTokens = src.OutputTokensDetails.ThinkingTokens
		}
	}
	if src.ServerToolUse != nil {
		if dst.ServerToolUse == nil {
			dst.ServerToolUse = &AnthropicServerToolUseUsage{}
		}
		if src.ServerToolUse.WebSearchRequests > dst.ServerToolUse.WebSearchRequests {
			dst.ServerToolUse.WebSearchRequests = src.ServerToolUse.WebSearchRequests
		}
	}
}

// ServerSideFallbackModel returns the model named by the fallback_message entry in
// usage.iterations — the attempt whose token counts the top-level usage mirrors,
// and therefore the model those tokens must be priced against. Returns nil on
// every ordinary response, which carries no iterations at all.
//
// Matched on entry type rather than position: the docs put the serving attempt
// last, but keying on the type says what we mean and survives a shape change.
func (u *AnthropicUsage) ServerSideFallbackModel() *string {
	if u == nil {
		return nil
	}
	var served *string
	for i := range u.Iterations {
		it := u.Iterations[i]
		if it.Type == nil || *it.Type != AnthropicUsageIterationTypeFallbackMessage {
			continue
		}
		if it.Model != nil && *it.Model != "" {
			m := *it.Model
			served = &m
		}
	}
	return served
}

// AnthropicServerToolUseUsage represents server tool use statistics in usage
type AnthropicServerToolUseUsage struct {
	WebSearchRequests int `json:"web_search_requests"` // Number of web search requests made
}

type AnthropicUsageCacheCreation struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
}

// ==================== STREAMING TYPES ====================

type AnthropicStreamEventType string

const (
	AnthropicStreamEventTypeMessageStart      AnthropicStreamEventType = "message_start"
	AnthropicStreamEventTypeMessageStop       AnthropicStreamEventType = "message_stop"
	AnthropicStreamEventTypeContentBlockStart AnthropicStreamEventType = "content_block_start"
	AnthropicStreamEventTypeContentBlockDelta AnthropicStreamEventType = "content_block_delta"
	AnthropicStreamEventTypeContentBlockStop  AnthropicStreamEventType = "content_block_stop"
	AnthropicStreamEventTypeMessageDelta      AnthropicStreamEventType = "message_delta"
	AnthropicStreamEventTypePing              AnthropicStreamEventType = "ping"
	AnthropicStreamEventTypeSafeguardsUpdate  AnthropicStreamEventType = "safeguards_update"
	AnthropicStreamEventTypeError             AnthropicStreamEventType = "error"
)

// AnthropicStreamEvent represents a single event in the Anthropic streaming response
type AnthropicStreamEvent struct {
	ID           *string                   `json:"id,omitempty"`
	Type         AnthropicStreamEventType  `json:"type"`
	Message      *AnthropicMessageResponse `json:"message,omitempty"`
	Index        *int                      `json:"index,omitempty"`
	ContentBlock *AnthropicContentBlock    `json:"content_block,omitempty"`
	Delta        *AnthropicStreamDelta     `json:"delta,omitempty"`
	Usage        *AnthropicUsage           `json:"usage,omitempty"`
	Error        *AnthropicStreamError     `json:"error,omitempty"`

	// SafeguardResults carries the Claude Code auto-mode server-side classifier
	// verdicts on a stream event (opaque, undocumented shape; the gateway
	// compatibility guide requires forwarding it unchanged).
	SafeguardResults json.RawMessage `json:"safeguard_results,omitempty"`
}

type AnthropicStreamDeltaType string

const (
	AnthropicStreamDeltaTypeText       AnthropicStreamDeltaType = "text_delta"
	AnthropicStreamDeltaTypeInputJSON  AnthropicStreamDeltaType = "input_json_delta"
	AnthropicStreamDeltaTypeThinking   AnthropicStreamDeltaType = "thinking_delta"
	AnthropicStreamDeltaTypeSignature  AnthropicStreamDeltaType = "signature_delta"
	AnthropicStreamDeltaTypeCitations  AnthropicStreamDeltaType = "citations_delta"
	AnthropicStreamDeltaTypeCompaction AnthropicStreamDeltaType = "compaction_delta"
)

// AnthropicStreamDelta represents incremental updates to content blocks during streaming (legacy)
type AnthropicStreamDelta struct {
	Type         AnthropicStreamDeltaType `json:"type,omitempty"`
	Text         *string                  `json:"text,omitempty"`
	Content      *string                  `json:"content,omitempty"` // For compaction_delta
	PartialJSON  *string                  `json:"partial_json,omitempty"`
	Thinking     *string                  `json:"thinking,omitempty"`
	Signature    *string                  `json:"signature,omitempty"`
	Citation     *AnthropicTextCitation   `json:"citation,omitempty"`     // For citations_delta
	StopReason   *AnthropicStopReason     `json:"stop_reason,omitempty"`  // only not present in "message_start" events
	StopDetails  *AnthropicStopDetails    `json:"stop_details,omitempty"` // refusal detail on the final message_delta; null unless stop_reason is "refusal"
	StopSequence *string                  `json:"stop_sequence"`
	// Container is the code-execution sandbox container, surfaced on the final
	// message_delta of a response that used the code execution tool.
	Container *AnthropicResponseContainer `json:"container,omitempty"`
	// SafeguardResults carries Claude Code's auto-mode verdicts on the final message_delta.
	SafeguardResults json.RawMessage `json:"safeguard_results,omitempty"`
}

// ==================== MODEL TYPES ====================

type AnthropicModel struct {
	ID             string          `json:"id"`
	Type           string          `json:"type"`
	DisplayName    string          `json:"display_name"`
	Description    string          `json:"description,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	MaxInputTokens *int            `json:"max_input_tokens,omitempty"`
	MaxTokens      *int            `json:"max_tokens,omitempty"`
	Capabilities   json.RawMessage `json:"capabilities,omitempty"`
}

type AnthropicListModelsResponse struct {
	Data    []AnthropicModel `json:"data"`
	FirstID *string          `json:"first_id,omitempty"`
	HasMore bool             `json:"has_more"`
	LastID  *string          `json:"last_id,omitempty"`
}

// ==================== ERROR TYPES ====================

// AnthropicMessageError represents an Anthropic messages API error response
type AnthropicMessageError struct {
	Type  string                      `json:"type"`  // always "error"
	Error AnthropicMessageErrorStruct `json:"error"` // Error details
}

// AnthropicMessageErrorStruct represents the error structure of an Anthropic messages API error response
type AnthropicMessageErrorStruct struct {
	Type    string                        `json:"type"`              // Error type
	Message string                        `json:"message"`           // Error message
	Details *AnthropicMessageErrorDetails `json:"details,omitempty"` // Machine-readable details some errors carry (e.g. thread error codes)
}

// AnthropicMessageErrorDetails is the optional machine-readable payload of an
// Anthropic error envelope. Clients key recovery behavior on ErrorCode (e.g.
// "thread_not_found" triggers a full-conversation replay, and
// "thread_unsupported_request" additionally drops the thread field for the
// rest of the session).
type AnthropicMessageErrorDetails struct {
	ErrorCode string `json:"error_code,omitempty"`
}

// AnthropicError represents the error response structure from Anthropic's API (legacy)
type AnthropicError struct {
	Type  string `json:"type"` // always "error"
	Error *struct {
		Type    string `json:"type"`    // Error type
		Message string `json:"message"` // Error message
	} `json:"error,omitempty"` // Error details
}

// AnthropicStreamError represents error events in the streaming response
type AnthropicStreamError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// ==================== FILE TYPES ====================

// AnthropicFileUploadRequest represents a request to upload a file.
type AnthropicFileUploadRequest struct {
	File        []byte  `json:"-"`                      // Raw file content (not serialized)
	Filename    string  `json:"filename"`               // Original filename
	Purpose     string  `json:"purpose"`                // Purpose of the file (e.g., "batch")
	ContentType *string `json:"content_type,omitempty"` // MIME type of the file
}

// AnthropicFileRetrieveRequest represents a request to retrieve a file.
type AnthropicFileRetrieveRequest struct {
	FileID string `json:"file_id"`
}

// AnthropicFileListRequest represents a request to list files.
type AnthropicFileListRequest struct {
	Limit int     `json:"limit"`
	After *string `json:"after"`
	Order *string `json:"order"`
}

// AnthropicFileDeleteRequest represents a request to delete a file.
type AnthropicFileDeleteRequest struct {
	FileID string `json:"file_id"`
}

// AnthropicFileContentRequest represents a request to get the content of a file.
type AnthropicFileContentRequest struct {
	FileID string `json:"file_id"`
}

// AnthropicFileResponse represents an Anthropic file response.
type AnthropicFileResponse struct {
	ID           string `json:"id"`
	Type         string `json:"type"`
	Filename     string `json:"filename"`
	MimeType     string `json:"mime_type,omitempty"`
	SizeBytes    int64  `json:"size_bytes"`
	CreatedAt    string `json:"created_at"`
	Downloadable *bool  `json:"downloadable,omitempty"`
}

// AnthropicFileListResponse represents the response from listing files.
type AnthropicFileListResponse struct {
	Data    []AnthropicFileResponse `json:"data"`
	HasMore bool                    `json:"has_more"`
	FirstID *string                 `json:"first_id,omitempty"`
	LastID  *string                 `json:"last_id,omitempty"`
}

// AnthropicFileDeleteResponse represents the response from deleting a file.
type AnthropicFileDeleteResponse struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// ToBifrostFileUploadResponse converts an Anthropic file response to Bifrost file upload response.
func (r *AnthropicFileResponse) ToBifrostFileUploadResponse(latency time.Duration, sendBackRawRequest bool, sendBackRawResponse bool, rawRequest interface{}, rawResponse interface{}) *schemas.BifrostFileUploadResponse {
	resp := &schemas.BifrostFileUploadResponse{
		ID:             r.ID,
		Object:         r.Type,
		Bytes:          r.SizeBytes,
		CreatedAt:      parseAnthropicFileTimestamp(r.CreatedAt),
		Filename:       r.Filename,
		ContentType:    r.MimeType,
		Downloadable:   r.Downloadable,
		Purpose:        schemas.FilePurposeBatch, // We hardcode as purpose is not supported by Anthropic
		Status:         schemas.FileStatusProcessed,
		StorageBackend: schemas.FileStorageAPI,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: latency.Milliseconds(),
		},
	}

	if sendBackRawRequest {
		resp.ExtraFields.RawRequest = rawRequest
	}

	if sendBackRawResponse {
		resp.ExtraFields.RawResponse = rawResponse
	}

	return resp
}

// ToBifrostFileRetrieveResponse converts an Anthropic file response to Bifrost file retrieve response.
func (r *AnthropicFileResponse) ToBifrostFileRetrieveResponse(latency time.Duration, sendBackRawRequest bool, sendBackRawResponse bool, rawRequest interface{}, rawResponse interface{}) *schemas.BifrostFileRetrieveResponse {
	resp := &schemas.BifrostFileRetrieveResponse{
		ID:             r.ID,
		Object:         r.Type,
		Bytes:          r.SizeBytes,
		CreatedAt:      parseAnthropicFileTimestamp(r.CreatedAt),
		Filename:       r.Filename,
		ContentType:    r.MimeType,
		Downloadable:   r.Downloadable,
		Purpose:        schemas.FilePurposeBatch,
		Status:         schemas.FileStatusProcessed,
		StorageBackend: schemas.FileStorageAPI,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: latency.Milliseconds(),
		},
	}

	if sendBackRawRequest {
		resp.ExtraFields.RawRequest = rawRequest
	}

	if sendBackRawResponse {
		resp.ExtraFields.RawResponse = rawResponse
	}

	return resp
}

// ToBifrostFileObject converts one file of an Anthropic file list to a Bifrost file object, with
// the purpose and status a Bifrost file list reports for Anthropic files.
func (r *AnthropicFileResponse) ToBifrostFileObject() schemas.FileObject {
	return schemas.FileObject{
		ID:           r.ID,
		Object:       r.Type,
		Bytes:        r.SizeBytes,
		CreatedAt:    parseAnthropicFileTimestamp(r.CreatedAt),
		Filename:     r.Filename,
		ContentType:  r.MimeType,
		Downloadable: r.Downloadable,
		Purpose:      schemas.FilePurposeBatch,
		Status:       schemas.FileStatusProcessed,
	}
}

// parseAnthropicFileTimestamp converts Anthropic ISO timestamp to Unix timestamp.
func parseAnthropicFileTimestamp(timestamp string) int64 {
	if timestamp == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return 0
	}
	return t.Unix()
}

// AnthropicCountTokensResponse models the payload returned by Anthropic's count tokens endpoint.
type AnthropicCountTokensResponse struct {
	InputTokens int `json:"input_tokens"`
}
