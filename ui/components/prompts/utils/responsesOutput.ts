import type { CompletionUsage, ResponsesOutputItem, ToolCall } from "@/lib/message";
import type { CostBreakdown, ResponsesResponseIncompleteDetails, ResponsesResponseUsage } from "@/lib/types/logs";

import { functionOutputs } from "./mcpTools";

type ResponsesUsage = ResponsesResponseUsage & { cost?: CostBreakdown | number };
type ResponseError = string | { message?: string; error?: string };

export interface ResponsesResult {
	output?: ResponsesOutputItem[] | null;
	usage?: ResponsesUsage | null;
	status?: string;
	message?: string;
	incomplete_details?: ResponsesResponseIncompleteDetails | null;
	error?: ResponseError | null;
	extra_fields?: {
		dropped_unsupported_tools?: string[];
		routing_info?: { provider?: string; model?: string; server_side_fallback_model?: string };
	};
}

export function responseError(error: ResponsesResult["error"]): string | undefined {
	return typeof error === "string" ? error : error?.error || error?.message;
}

export function toCompletionUsage(usage?: ResponsesUsage | null): CompletionUsage | undefined {
	if (!usage) return;
	const cost = typeof usage.cost === "number" ? usage.cost : usage.cost?.total_cost;
	const reasoning = usage.output_tokens_details?.reasoning_tokens;
	return {
		prompt_tokens: usage.input_tokens,
		completion_tokens: usage.output_tokens,
		total_tokens: usage.total_tokens,
		...(reasoning != null && { reasoning_tokens: reasoning }),
		...(cost != null && { cost }),
	};
}

/** Project only visible content and actionable calls into the legacy chat payload. */
export function reduceResponsesOutput(items: ResponsesOutputItem[]) {
	let content = "";
	const toolCalls: ToolCall[] = [];
	const outputs = functionOutputs(items);
	for (const item of items) {
		if (item.type === "function_call" && item.call_id && item.name && !outputs.has(item.call_id)) {
			toolCalls.push({ type: "function", id: item.call_id, function: { name: item.name, arguments: item.arguments ?? "" } });
		} else if (item.type === "message" || item.type === "refusal" || (!item.type && item.role === "assistant")) {
			if (typeof item.content === "string") {
				content += item.content;
				continue;
			}
			for (const part of item.content ?? []) {
				if (part?.type === "output_text") content += part.text ?? "";
				if (part?.type === "refusal") content += part.refusal ?? "";
			}
			if (item.type === "refusal" && !item.content?.length) content += item.refusal ?? "";
		}
	}
	return { content, toolCalls, items };
}