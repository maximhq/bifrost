import i18n from "@/lib/i18n";
import { Message, toFunctionCall, toResponsesInput, type ToolCall, type VariableMap, replaceVariablesInMessages } from "@/lib/message";
import { getErrorMessage } from "@/lib/store";
import type { ModelParams } from "@/lib/types/prompts";
import { getBasePath } from "@/lib/utils/basePath";
import { reduceResponsesOutput, responseError, toCompletionUsage, type ResponsesResult } from "./responsesOutput";
import { toResponsesParams } from "./responsesParams";
import { droppedWebSearch } from "./webSearch";
import { parseResponsesSSE, reduceResponsesEvent } from "./responsesStream";
import { RunCapture, type RunDetails } from "./runDetails";

export interface ExecutionConfig {
	provider: string;
	model: string;
	modelParams: ModelParams;
	apiKeyId: string;
	variables?: VariableMap;
	customHeaders?: Record<string, string>;
	/** Headers and body fields added by playground features, keyed by the feature that owns them. */
	requestExtras?: Record<string, RequestExtra>;
}

/** Request additions one playground feature contributes to every run. */
export interface RequestExtra {
	headers?: Record<string, string>;
	body?: Record<string, unknown>;
}

/**
 * Origin (plus base path) that playground requests are sent to: the page's own, like every other
 * dashboard call. In development the Go server serves /v1 on the address the browser opened.
 */
function getBaseUrl() {
	return `${window.location.origin}${getBasePath()}`;
}

function buildHeaders(config: Pick<ExecutionConfig, "apiKeyId" | "customHeaders" | "requestExtras">): Record<string, string> {
	const headers: Record<string, string> = { "Content-Type": "application/json" };
	if (config.apiKeyId && config.apiKeyId !== "__auto__") {
		if (config.apiKeyId.startsWith("sk-bf-")) {
			headers["Authorization"] = `Bearer ${config.apiKeyId}`;
		} else {
			headers["x-bf-api-key-id"] = config.apiKeyId;
		}
	}
	const extraHeaders = Object.values(config.requestExtras ?? {}).map((extra) => extra.headers ?? {});
	const reserved = new Set(["content-type", "authorization", "x-bf-api-key-id"]);
	for (const source of [config.customHeaders ?? {}, ...extraHeaders]) {
		// Typed custom headers skip blank values; a feature's headers are sent as given, so an empty value can mean "none".
		const keepEmpty = source !== config.customHeaders;
		for (const [name, value] of Object.entries(source)) {
			const trimmedName = name.trim();
			const trimmedValue = value.trim();
			if (!trimmedName || (!trimmedValue && !keepEmpty)) continue;
			if (reserved.has(trimmedName.toLowerCase())) {
				console.warn(`Ignoring custom header "${trimmedName}" — reserved by the playground.`);
				continue;
			}
			headers[trimmedName] = trimmedValue;
		}
	}
	return headers;
}

export interface ExecutionCallbacks {
	onStreamingStart: (allMessages: Message[], placeholder: Message) => void;
	onStreamChunk: (content: string) => void;
	/** Called with the response as reduced so far, after every stream event. */
	onStreamUpdate?: (result: ResponsesResult) => void;
	/** `result` is the full response, including fields the saved message does not keep. */
	onComplete: (message: Message, result: ResponsesResult, details: RunDetails) => void;
	onEmptyResponse: () => void;
	onError: (error: string, details?: RunDetails) => void;
	onCancelled?: (id: string, details: RunDetails) => void;
	onFinally: () => void;
}

async function readResponsesStream(
	response: Response,
	capture: RunCapture,
	{ onStreamChunk, onStreamUpdate }: Pick<ExecutionCallbacks, "onStreamChunk" | "onStreamUpdate">,
): Promise<ResponsesResult> {
	const reader = response.body?.getReader();
	if (!reader) throw new Error(i18n.t("promptRepo.noResponseBody", { ns: "config" }));

	const decoder = new TextDecoder();
	let buffer = "";
	let result: ResponsesResult = {};
	let content = "";
	while (true) {
		const { done, value } = await reader.read();
		const { events, rest } = parseResponsesSSE(buffer + decoder.decode(value, { stream: !done }), done);
		buffer = rest;
		for (const event of events) {
			capture.event(event);
			result = reduceResponsesEvent(result, event);
			if (result.status === "failed" || result.error) return result;
			onStreamUpdate?.(result);
			if (event.type === "response.output_text.delta" || event.type === "response.refusal.delta") {
				content += event.delta ?? "";
				onStreamChunk(content);
			}
		}
		if (done) return result;
	}
}

/** Body for /v1/responses (and endpoints that take the same body), with variables already replaced. */
export function buildResponsesBody(messages: Message[], config: ExecutionConfig): Record<string, unknown> {
	const extraBody = Object.values(config.requestExtras ?? {}).map((extra) => extra.body ?? {});
	return {
		...toResponsesParams(config.modelParams),
		...Object.assign({}, ...extraBody),
		model: `${config.provider}/${config.model}`,
		input: toResponsesInput(messages, config.provider, config.model),
	};
}

export { buildHeaders as buildRequestHeaders, getBaseUrl as getRequestBaseUrl };

export async function executePrompt(
	currentMessages: Message[],
	pendingMessage: Message | undefined,
	config: ExecutionConfig,
	callbacks: ExecutionCallbacks,
	signal?: AbortSignal,
) {
	let allMessages: Message[];
	if (pendingMessage) {
		allMessages = [...currentMessages, pendingMessage];
	} else {
		allMessages = [...currentMessages];
	}

	const placeholder = Message.response("");
	callbacks.onStreamingStart(allMessages, placeholder);

	// Replace Jinja2 variables before sending to the API
	const resolvedMessages = config.variables ? replaceVariablesInMessages(allMessages, config.variables) : allMessages;

	let capture: RunCapture | undefined;
	let result: ResponsesResult | undefined;
	let errorResponse: unknown;
	try {
		const url = `${getBaseUrl()}/v1/responses`;
		const headers = buildHeaders(config);
		const body = JSON.stringify(buildResponsesBody(resolvedMessages, config));
		capture = new RunCapture(url, headers, body, `${config.provider}/${config.model}`);
		const response = await fetch(url, { method: "POST", headers, signal, body });
		capture.response(response);

		if (!response.ok) {
			const text = await response.text();
			try {
				result = JSON.parse(text);
				errorResponse = result;
			} catch {
				errorResponse = text;
			}
			throw new Error(responseError(result?.error) || result?.message || `HTTP error! status: ${response.status}`);
		}

		result = response.headers.get("content-type")?.includes("text/event-stream")
			? await readResponsesStream(response, capture, callbacks)
			: ((await response.json()) as ResponsesResult);
		if (result.status === "failed" || result.status === "error" || result.error) {
			errorResponse = result;
			throw new Error(responseError(result.error) || result.message || i18n.t("promptRepo.responseFailed", { ns: "config" }));
		}

		const { content, toolCalls, items } = reduceResponsesOutput(result.output?.filter(Boolean) ?? []);
		const incompleteReason = result.status === "incomplete" ? result.incomplete_details?.reason || "incomplete" : undefined;
		if (!items.length && !incompleteReason) {
			callbacks.onEmptyResponse();
			return;
		}

		if (result.extra_fields?.dropped_unsupported_tools?.includes("web_search")) droppedWebSearch.add(items);
		const routing = result.extra_fields?.routing_info;
		callbacks.onComplete(
			Message.assistantResult({
				content,
				toolCalls,
				usage: toCompletionUsage(result.usage),
				incompleteReason,
				responses: {
					provider: routing?.provider || config.provider,
					model: routing?.server_side_fallback_model || routing?.model || config.model,
					items,
				},
			}),
			result,
			capture.finish(result),
		);
	} catch (err) {
		if (err instanceof DOMException && err.name === "AbortError") {
			if (capture) callbacks.onCancelled?.(placeholder.id, capture.finish({ status: "cancelled" }));
		} else {
			const message = getErrorMessage(err);
			callbacks.onError(message, capture?.finish(result, errorResponse || message));
		}
	} finally {
		callbacks.onFinally();
	}
}

export class MCPAuthRequiredError extends Error {
	kind: "oauth" | "headers";
	mcpClientName: string;
	authorizeUrl: string;

	constructor(opts: { kind: "oauth" | "headers"; mcpClientName: string; authorizeUrl: string; message: string }) {
		super(opts.message);
		this.name = "MCPAuthRequiredError";
		this.kind = opts.kind;
		this.mcpClientName = opts.mcpClientName;
		this.authorizeUrl = opts.authorizeUrl;
	}
}

export async function executeToolCall(
	toolCall: ToolCall,
	config: Pick<ExecutionConfig, "apiKeyId" | "customHeaders" | "requestExtras">,
): Promise<string> {
	const headers = buildHeaders(config);

	const response = await fetch(`${getBaseUrl()}/v1/mcp/tool/execute?format=responses`, {
		method: "POST",
		headers,
		body: JSON.stringify(toFunctionCall(toolCall)),
	});

	if (!response.ok) {
		let errorMessage = `HTTP error! status: ${response.status}`;
		try {
			const data = await response.json();
			errorMessage = data.error?.message || data.error?.error || errorMessage;

			const authRequired = data.extra_fields?.mcp_auth_required;
			if (authRequired) {
				throw new MCPAuthRequiredError({
					kind: authRequired.kind,
					mcpClientName: authRequired.mcp_client_name || i18n.t("promptRepo.mcpServerFallback", { ns: "config" }),
					authorizeUrl: authRequired.authorize_url || authRequired.submit_url || "",
					message: authRequired.message || errorMessage,
				});
			}
		} catch (e) {
			if (e instanceof MCPAuthRequiredError) throw e;
		}
		throw new Error(errorMessage);
	}

	const data = await response.json();
	return typeof data.output === "string" ? data.output : (JSON.stringify(data.output) ?? "");
}