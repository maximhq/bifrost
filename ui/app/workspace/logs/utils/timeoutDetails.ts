import type { BifrostError } from "@/lib/types/logs";

type TimeoutSource = NonNullable<NonNullable<BifrostError["extra_fields"]>["timeout_source"]>;

const sourceLabels = {
	bifrost_context_deadline: "logs.detail.timeoutDiagnostics.sources.bifrostContextDeadline",
	bifrost_http_client_timeout: "logs.detail.timeoutDiagnostics.sources.bifrostHTTPClient",
	upstream_connection_timeout: "logs.detail.timeoutDiagnostics.sources.upstreamConnectionTimeout",
	upstream_connection_error: "logs.detail.timeoutDiagnostics.sources.upstreamConnectionError",
	upstream_http_504: "logs.detail.timeoutDiagnostics.sources.upstreamHTTP504",
	unknown_timeout: "logs.detail.timeoutDiagnostics.sources.unknown",
} as const satisfies Record<TimeoutSource, string>;

type TimeoutDetail =
	| {
			label: "logs.detail.timeoutDiagnostics.source";
			value: (typeof sourceLabels)[TimeoutSource];
	  }
	| {
			label:
				| "logs.detail.timeoutDiagnostics.elapsed"
				| "logs.detail.timeoutDiagnostics.configured"
				| "logs.detail.timeoutDiagnostics.responseReceived";
			value: string | boolean;
	  };

export function getTimeoutDetails(error: BifrostError | undefined, locale: string): TimeoutDetail[] {
	const fields = error?.extra_fields;
	if (!fields?.timeout_source) return [];

	const sourceLabel = Object.hasOwn(sourceLabels, fields.timeout_source)
		? sourceLabels[fields.timeout_source]
		: sourceLabels.unknown_timeout;
	const details: TimeoutDetail[] = [{ label: "logs.detail.timeoutDiagnostics.source", value: sourceLabel }];
	if (typeof fields.elapsed_ms === "number") {
		details.push({
			label: "logs.detail.timeoutDiagnostics.elapsed",
			value: `${(fields.elapsed_ms / 1000).toLocaleString(locale, { minimumFractionDigits: 2, maximumFractionDigits: 2 })} s (${fields.elapsed_ms.toLocaleString(locale)} ms)`,
		});
	}
	if (typeof fields.configured_timeout_seconds === "number" && fields.configured_timeout_seconds > 0) {
		details.push({
			label: "logs.detail.timeoutDiagnostics.configured",
			value: `${fields.configured_timeout_seconds.toLocaleString(locale)} s`,
		});
	}
	if (typeof fields.upstream_response_received === "boolean") {
		details.push({ label: "logs.detail.timeoutDiagnostics.responseReceived", value: fields.upstream_response_received });
	}
	return details;
}