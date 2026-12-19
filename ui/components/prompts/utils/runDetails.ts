import type { CompletionUsage } from "@/lib/message";
import type { CacheMetadata, CostBreakdown } from "@/lib/types/logs";
import { toCompletionUsage, type ResponsesResult } from "./responsesOutput";
import type { ResponsesEvent } from "./responsesStream";

export interface RunExtraFields {
	provider?: string;
	resolved_model_used?: string;
	routing_info?: {
		provider?: string;
		model?: string;
		server_side_fallback_model?: string;
		resolved_key_alias?: { model_id?: string };
		key?: string;
		is_fallback?: boolean;
	};
	cache_debug?: CacheMetadata;
	latency?: number;
	upstream_latency?: number;
	dropped_unsupported_tools?: string[];
	billed_usage?: Omit<Partial<CompletionUsage>, "cost"> & { cost?: CostBreakdown };
	provider_response_headers?: Record<string, string>;
	raw_request?: unknown;
	raw_response?: unknown;
}

export interface RunDetails {
	request: { url: string; headers: Record<string, string>; body: string; model: string };
	httpStatus?: number;
	logId?: string;
	browserMs: number;
	status?: string;
	model?: string;
	usage?: ResponsesResult["usage"];
	extra_fields?: RunExtraFields;
	errorResponse?: unknown;
}

export function maskHeaders(headers: Record<string, string>) {
	return Object.fromEntries(
		Object.entries(headers).map(([name, value]) => [
			name,
			/auth|key|token|secret|password|cookie|credential|signature|^x-bf-vk$/i.test(name) || /^(Bearer\s|sk-)/i.test(value)
				? "********"
				: value,
		]),
	);
}

export function runSummary({ extra_fields: extra, model, usage }: RunDetails) {
	const route = extra?.routing_info;
	const provider = route?.provider || extra?.provider;
	const usedModel =
		route?.server_side_fallback_model || route?.resolved_key_alias?.model_id || extra?.resolved_model_used || route?.model || model;
	const billed = extra?.billed_usage;
	return {
		used: [provider, usedModel].filter(Boolean).join("/"),
		fallback: route ? Boolean(route.is_fallback || route.server_side_fallback_model) : undefined,
		usage: toCompletionUsage(usage) ?? (billed && { ...billed, cost: billed.cost?.total_cost }),
	};
}

// A gateway configured with extra_fields_placement=headers omits extra_fields from the body.
function headerMetadata(headers: Headers): RunExtraFields {
	const get = (name: string) => headers.get(`x-bifrost-${name}`) || undefined;
	const number = (name: string) => {
		const value = Number(get(name));
		return Number.isFinite(value) ? value : undefined;
	};
	const provider = get("routing-info-provider") || get("provider");
	const alias = get("routing-info-alias-model-id");
	const hit = get("cache-hit");
	return {
		routing_info: provider
			? {
					provider,
					model: get("routing-info-model"),
					key: get("routing-info-key"),
					is_fallback: get("routing-info-is-fallback") === "true" || (number("fallback-index") ?? 0) > 0,
					server_side_fallback_model: get("routing-info-server-side-fallback-model"),
					resolved_key_alias: alias ? { model_id: alias } : undefined,
				}
			: undefined,
		resolved_model_used: get("resolved-model"),
		latency: number("latency-ms"),
		upstream_latency: number("upstream-latency-ms"),
		cache_debug: hit ? { cache_hit: hit === "true", hit_type: get("cache-hit-type") } : undefined,
		dropped_unsupported_tools: get("dropped-unsupported-tools")?.split(","),
	};
}

// Error payloads and gateway metadata are shown separately, including on SSE failures.
function errorPayload(error: unknown): unknown {
	if (!error || typeof error !== "object" || Array.isArray(error)) return error;
	const { extra_fields: _extra, ...payload } = error as ResponsesResult;
	return payload;
}

// Stream frames carry gateway metadata alongside the nested Responses snapshot.
// Keep the raw frames in order, without copying the growing array on each delta.
export class RunCapture {
	private readonly start = performance.now();
	private readonly frames: unknown[] = [];
	private readonly details: RunDetails;

	constructor(url: string, headers: Record<string, string>, body: string, model: string) {
		this.details = { request: { url, headers: maskHeaders(headers), body, model }, browserMs: 0 };
	}

	response(response: Response) {
		this.details.httpStatus = response.status;
		this.details.extra_fields = headerMetadata(response.headers);
		this.details.logId = response.headers.get("x-bifrost-request-id") || undefined;
	}

	event(event: ResponsesEvent) {
		const extra = event.response?.extra_fields ? { ...event.response.extra_fields, ...event.extra_fields } : event.extra_fields;
		if (extra?.raw_response != null) this.frames.push(extra.raw_response);
		if (extra) this.details.extra_fields = { ...this.details.extra_fields, ...extra };
		if (event.type === "error" || event.type === "response.failed") {
			this.details.errorResponse = errorPayload({ ...event, response: errorPayload(event.response) });
			this.details.usage = event.response?.usage;
			this.details.model = event.response?.model;
		}
	}

	finish(result?: ResponsesResult, error?: unknown): RunDetails {
		const details = this.details;
		details.browserMs = performance.now() - this.start;
		details.status = result?.status ?? (error != null ? "failed" : "completed");
		details.model = result?.model ?? details.model;
		details.usage = result?.usage ?? details.usage;
		details.errorResponse ??= errorPayload(error);
		if (result?.extra_fields) details.extra_fields = { ...details.extra_fields, ...result.extra_fields };
		const extra = details.extra_fields;
		if (extra?.provider_response_headers) extra.provider_response_headers = maskHeaders(extra.provider_response_headers);
		if (extra && this.frames.length) extra.raw_response = this.frames;
		return details;
	}
}