import type { ResponsesOutputItem } from "@/lib/message";
import type { ModelParams } from "@/lib/types/prompts";

/** Only expose the provider's summaries and reasoning_text blocks, never signatures or ciphertext. */
export function getReasoningParts(items?: ResponsesOutputItem[] | null) {
	const parts: string[] = [];
	let encryptedOnly = false;
	for (const item of items ?? []) {
		if (item?.type !== "reasoning") continue;
		const start = parts.length;
		for (const summary of item.summary ?? []) {
			if (summary?.text?.trim()) parts.push(summary.text);
		}
		if (Array.isArray(item.content)) {
			for (const block of item.content) {
				if (block?.type === "reasoning_text" && block.text?.trim()) parts.push(block.text);
			}
		}
		if (parts.length === start && item.encrypted_content?.trim()) encryptedOnly = true;
	}
	return { text: parts.join("\n\n"), encryptedOnly };
}

export function showReasoningControls(params: ModelParams, supportsReasoning?: boolean) {
	return supportsReasoning !== false || params.reasoning != null || params.reasoning_effort != null;
}

export function readReasoning(params: ModelParams): { effort?: string; summary?: string } {
	// Match toResponsesParams when both spellings occur in a saved version.
	return { effort: params.reasoning_effort ?? params.reasoning?.effort, summary: params.reasoning?.summary };
}

export function updateReasoning(params: ModelParams, field: "effort" | "summary", value?: string): ModelParams {
	const next = { ...params };
	const reasoning = { ...params.reasoning };
	if (params.reasoning_effort != null) reasoning.effort = params.reasoning_effort;
	delete next.reasoning_effort;
	if (value === undefined) delete reasoning[field];
	else reasoning[field] = value;
	if (Object.keys(reasoning).length) next.reasoning = reasoning;
	else delete next.reasoning;
	return next;
}