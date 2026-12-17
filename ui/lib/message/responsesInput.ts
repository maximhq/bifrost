import type { ResponsesMessage, ResponsesMessageContentBlock } from "@/lib/types/logs";
import type { Message } from "./message";
import { MessageRole, MessageType, type MessageContent, type ToolCall } from "./types";

function toInputPart(part: MessageContent): ResponsesMessageContentBlock {
	switch (part.type) {
		case "text":
			return { type: "input_text", text: part.text };
		case "image_url":
			return { type: "input_image", image_url: part.image_url?.url, detail: part.image_url?.detail };
		case "file":
			return { type: "input_file", file_data: part.file?.file_data, file_id: part.file?.file_id, filename: part.file?.filename };
		case "input_audio":
			return { type: "input_audio", input_audio: part.input_audio };
	}
}

export function toFunctionCall(call: ToolCall): ResponsesMessage {
	return { type: "function_call", call_id: call.id, name: call.function.name, arguments: call.function.arguments };
}

/** Provider-specific items (including signed reasoning) are valid only in their original model's history. */
export function toResponsesInput(messages: Message[], provider: string, model: string): ResponsesMessage[] {
	const input: ResponsesMessage[] = [];
	for (const message of messages) {
		if (message.type === MessageType.CompletionError) continue;
		const role = message.role ?? MessageRole.ASSISTANT;
		if (role === MessageRole.TOOL) {
			input.push({ type: "function_call_output", call_id: message.toolCallId, output: message.content });
		} else if (role === MessageRole.ASSISTANT) {
			const saved = message.responses;
			if (saved?.items.length && saved.provider === provider && saved.model === model) {
				input.push(...saved.items);
				continue;
			}
			if (message.content) {
				input.push({ type: "message", role, content: [{ type: "output_text", text: message.content }] });
			}
			const calls = message.toolCalls;
			if (calls) input.push(...calls.map(toFunctionCall));
		} else {
			const payload = message.payload;
			const parts =
				payload && "content" in payload && Array.isArray(payload.content)
					? payload.content.map(toInputPart)
					: [{ type: "input_text" as const, text: message.content }];
			input.push({ type: "message", role, content: parts });
		}
	}
	return input;
}