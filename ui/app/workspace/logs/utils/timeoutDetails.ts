import type { BifrostError } from "@/lib/types/logs";

interface TimeoutDetail {
	label:
		| "logs.detail.timeoutDiagnostics.source"
		| "logs.detail.timeoutDiagnostics.elapsed"
		| "logs.detail.timeoutDiagnostics.configured"
		| "logs.detail.timeoutDiagnostics.responseReceived";
	value: string | boolean;
}

export function getTimeoutDetails(error?: BifrostError): TimeoutDetail[] {
	const fields = error?.extra_fields;
	if (!fields?.timeout_source) return [];

	const details: TimeoutDetail[] = [{ label: "logs.detail.timeoutDiagnostics.source", value: fields.timeout_source }];
	if (typeof fields.elapsed_ms === "number") {
		details.push({
			label: "logs.detail.timeoutDiagnostics.elapsed",
			value: `${(fields.elapsed_ms / 1000).toFixed(2)} s (${fields.elapsed_ms} ms)`,
		});
	}
	if (typeof fields.configured_timeout_seconds === "number" && fields.configured_timeout_seconds > 0) {
		details.push({ label: "logs.detail.timeoutDiagnostics.configured", value: `${fields.configured_timeout_seconds} s` });
	}
	if (typeof fields.upstream_response_received === "boolean") {
		details.push({ label: "logs.detail.timeoutDiagnostics.responseReceived", value: fields.upstream_response_received });
	}
	return details;
}