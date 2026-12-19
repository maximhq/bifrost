import type { ResponsesOutputItem } from "@/lib/message";
import type { ResponsesResult } from "./responsesOutput";

export interface ResponsesEvent {
	type: string;
	response?: ResponsesResult;
	extra_fields?: ResponsesResult["extra_fields"];
	error?: ResponsesResult["error"];
	message?: string;
	output_index?: number;
	content_index?: number;
	summary_index?: number;
	item?: ResponsesOutputItem;
	item_id?: string;
	delta?: string;
	arguments?: string;
}

/** Parse complete SSE frames, retaining a split frame for the next decoded chunk. */
export function parseResponsesSSE(buffer: string, eof = false) {
	const frames = buffer.split(/\r?\n\r?\n/);
	const rest = eof ? "" : (frames.pop() ?? "");
	const events: ResponsesEvent[] = [];
	for (const frame of frames) {
		let event = "";
		const lines: string[] = [];
		for (const line of frame.split(/\r?\n/)) {
			if (line.startsWith("event:")) event = line.slice(6).trim();
			if (line.startsWith("data:")) lines.push(line.slice(5).trimStart());
		}
		const data = lines.join("\n");
		if (!data || data === "[DONE]") continue;
		try {
			const payload = JSON.parse(data);
			events.push({ ...payload, type: event || payload.type });
		} catch {
			// Skip a malformed frame; the terminal snapshot still carries the full output.
		}
	}
	return { events, rest };
}

/** Some providers omit the terminal snapshot. Keep indexed items until the server supplies one. */
export function reduceResponsesEvent(state: ResponsesResult, event: ResponsesEvent): ResponsesResult {
	if (event.type === "error" || event.type === "response.failed") {
		return { status: "failed", error: event.response?.error ?? event.error ?? event.message };
	}
	if (event.type === "response.completed" || event.type === "response.incomplete") {
		const response = event.response;
		return {
			...response,
			status: response?.status ?? event.type.slice("response.".length),
			output: response?.output ?? state.output,
			extra_fields: event.extra_fields ?? response?.extra_fields,
		};
	}

	const output = state.output?.slice() ?? [];
	const index = event.output_index ?? 0;
	const item = output[index] ?? { id: event.item_id };
	const delta = event.delta ?? "";
	switch (event.type) {
		case "response.output_item.added":
		case "response.output_item.done":
			if (event.item) output[index] = event.item;
			break;
		case "response.function_call_arguments.delta":
		case "response.function_call_arguments.done":
			output[index] = { ...item, type: "function_call", arguments: event.arguments ?? (item.arguments ?? "") + delta };
			break;
		case "response.reasoning_summary_text.delta": {
			const summary = item.summary?.slice() ?? [];
			const part = event.summary_index ?? 0;
			summary[part] = { ...summary[part], type: "summary_text", text: (summary[part]?.text ?? "") + delta };
			output[index] = { ...item, type: "reasoning", summary };
			break;
		}
		case "response.reasoning_text.delta":
		case "response.output_text.delta":
		case "response.refusal.delta": {
			const content = Array.isArray(item.content) ? item.content.slice() : [];
			const part = event.content_index ?? 0;
			const previous = content[part];
			const reasoning = event.type === "response.reasoning_text.delta";
			content[part] =
				event.type === "response.refusal.delta"
					? { ...previous, type: "refusal", refusal: (previous?.refusal ?? "") + delta }
					: { ...previous, type: reasoning ? "reasoning_text" : "output_text", text: (previous?.text ?? "") + delta };
			output[index] = reasoning ? { ...item, type: "reasoning", content } : { ...item, type: "message", role: "assistant", content };
			break;
		}
		default:
			return state;
	}
	return { ...state, output };
}