import { describe, expect, it } from "vitest";

import { getTimeoutDetails } from "@/app/workspace/logs/utils/timeoutDetails";
import type { BifrostError } from "@/lib/types/logs";

describe("getTimeoutDetails", () => {
	const error: BifrostError = { is_bifrost_error: true, error: { message: "request timed out" } };

	it("shows elapsed and configured time separately and retains upstream response status", () => {
		expect(
			getTimeoutDetails(
				{
					...error,
					extra_fields: {
						timeout_source: "upstream_connection_timeout",
						configured_timeout_seconds: 600,
						elapsed_ms: 27_000,
						upstream_response_received: false,
					},
				},
				"en",
			),
		).toEqual([
			{ label: "logs.detail.timeoutDiagnostics.source", value: "logs.detail.timeoutDiagnostics.sources.upstreamConnectionTimeout" },
			{ label: "logs.detail.timeoutDiagnostics.elapsed", value: "27.00 s (27,000 ms)" },
			{ label: "logs.detail.timeoutDiagnostics.configured", value: "600 s" },
			{ label: "logs.detail.timeoutDiagnostics.responseReceived", value: false },
		]);
	});

	it("uses the selected locale for all timeout numbers", () => {
		const details = getTimeoutDetails(
			{
				...error,
				extra_fields: { timeout_source: "upstream_http_504", elapsed_ms: 27_000, configured_timeout_seconds: 1_200 },
			},
			"de",
		);
		expect(details.map(({ value }) => value)).toEqual([
			"logs.detail.timeoutDiagnostics.sources.upstreamHTTP504",
			"27,00 s (27.000 ms)",
			"1.200 s",
		]);
	});

	it("omits timeout diagnostics for errors with no attributed source", () => {
		expect(getTimeoutDetails(error, "en")).toEqual([]);
	});

	it("does not invent missing values for a partially populated timeout", () => {
		expect(getTimeoutDetails({ ...error, extra_fields: { timeout_source: "unknown_timeout" } }, "en")).toEqual([
			{ label: "logs.detail.timeoutDiagnostics.source", value: "logs.detail.timeoutDiagnostics.sources.unknown" },
		]);
	});
});