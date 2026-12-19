import { type Message, replaceVariablesInMessages } from "@/lib/message";
import { useEffect, useRef, useState } from "react";
import { buildRequestHeaders, buildResponsesBody, type ExecutionConfig, getRequestBaseUrl } from "../utils/executor";

// The count endpoint rejects run-only fields such as store, max_output_tokens, temperature and include,
// so send only what shapes the input.
const countFields = ["model", "input", "instructions", "tools", "tool_choice", "reasoning", "text", "truncation", "parallel_tool_calls"];

export function buildTokenCountBody(messages: Message[], pending: Message | undefined, config: ExecutionConfig) {
	const all = pending ? [...messages, pending] : messages;
	const resolved = config.variables ? replaceVariablesInMessages(all, config.variables) : all;
	const body = buildResponsesBody(resolved, config);
	return Object.fromEntries(countFields.filter((field) => body[field] !== undefined).map((field) => [field, body[field]]));
}

export function parseTokenCount(data: unknown) {
	if (!data || typeof data !== "object" || "error" in data || !("input_tokens" in data)) return null;
	const count = data.input_tokens;
	return typeof count === "number" && Number.isSafeInteger(count) && count >= 0 ? count : null;
}

// Include routing and authorization headers without retaining keys or attachment data in the cache.
export function tokenCountKey(body: Record<string, unknown>, headers: Record<string, string>) {
	const json = JSON.stringify([body, headers], (_, value) =>
		value && typeof value === "object" && !Array.isArray(value)
			? Object.fromEntries(
					Object.keys(value)
						.sort()
						.map((key) => [key, value[key]]),
				)
			: value,
	);
	let a = 0x811c9dc5;
	let b = 5381;
	for (let i = 0; i < json.length; i++) {
		const code = json.charCodeAt(i);
		a = Math.imul(a ^ code, 16777619);
		b = Math.imul(b, 33) ^ code;
	}
	return `${a}:${b}`;
}

export function useInputTokenCount(messages: Message[], pending: Message | undefined, config: ExecutionConfig, isStreaming: boolean) {
	const cache = useRef(new Map<string, number>());
	const [count, setCount] = useState<number | "loading" | null>(null);

	useEffect(() => {
		setCount(null);
		if (isStreaming || !config.provider || !config.model || (!messages.length && !pending)) return;
		const controller = new AbortController();
		const { signal } = controller;
		const timer = setTimeout(async () => {
			try {
				const body = buildTokenCountBody(messages, pending, config);
				const headers = buildRequestHeaders(config);
				const key = tokenCountKey(body, headers);
				const cached = cache.current.get(key);
				if (cached !== undefined) {
					setCount(cached);
					return;
				}
				setCount("loading");
				const response = await fetch(`${getRequestBaseUrl()}/v1/responses/input_tokens`, {
					method: "POST",
					headers,
					body: JSON.stringify(body),
					signal,
				});
				const result = response.ok ? parseTokenCount(await response.json()) : null;
				if (signal.aborted) return;
				if (result !== null) {
					const entries = cache.current;
					if (entries.size >= 32) entries.delete(entries.keys().next().value!);
					entries.set(key, result);
				}
				setCount(result);
			} catch {
				if (!signal.aborted) setCount(null);
			}
		}, 600);
		return () => {
			clearTimeout(timer);
			controller.abort();
		};
	}, [messages, pending, config, isStreaming]);
	return count;
}