import { describe, expect, it } from "vitest";
import { maskHeaders, RunCapture, runSummary } from "./runDetails";

const capture = () => new RunCapture("/v1/responses", {}, "{}", "primary/model");
const usage = { input_tokens: 2, output_tokens: 3, total_tokens: 5, cost: { total_cost: 0 } };

describe("request inspector", () => {
	it("masks credentials case-insensitively without changing the outgoing headers", () => {
		const headers = {
			Authorization: "Bearer sk-bf-secret",
			"X-bf-API-key-ID": "abc",
			"api-key": "another",
			"X-Auth-Token": "jwt",
			"X-Custom": "Bearer secret",
			"X-Bf-Vk": "private",
			"Proxy-Authorization": "Basic encoded",
			Cookie: "session",
		};
		const masked = maskHeaders(headers);
		expect(Object.values(masked)).toEqual(Object.keys(headers).map(() => "********"));
		expect(headers.Authorization).toBe("Bearer sk-bf-secret");
		expect(maskHeaders({ "Content-Type": "application/json", "x-bf-send-back-raw-request": "true" })).toEqual({
			"Content-Type": "application/json",
			"x-bf-send-back-raw-request": "true",
		});
	});

	it("uses key aliases and server-side fallbacks, preserving zero costs and times", () => {
		const route = { provider: "other", model: "name", resolved_key_alias: { model_id: "alias" }, key: "key name", is_fallback: true };
		const details = capture().finish({
			usage,
			extra_fields: { latency: 0, routing_info: route, provider_response_headers: { "set-cookie": "private" } },
		});
		expect(details.extra_fields).toMatchObject({ latency: 0, provider_response_headers: { "set-cookie": "********" } });
		expect(runSummary(details)).toMatchObject({
			used: "other/alias",
			fallback: true,
			usage: { prompt_tokens: 2, completion_tokens: 3, total_tokens: 5, cost: 0 },
		});
		const server = capture().finish({
			extra_fields: { routing_info: { ...route, is_fallback: false, server_side_fallback_model: "served" } },
		});
		expect(runSummary(server)).toMatchObject({ used: "other/served", fallback: true });
	});

	it("reads metadata from response headers when the body omits extra_fields", () => {
		const run = capture();
		run.response(
			new Response(null, {
				headers: {
					"x-bifrost-routing-info-provider": "provider",
					"x-bifrost-routing-info-model": "served",
					"x-bifrost-routing-info-key": "key name",
					"x-bifrost-fallback-index": "1",
					"x-bifrost-upstream-latency-ms": "0",
					"x-bifrost-latency-ms": "21",
					"x-bifrost-cache-hit": "true",
					"x-bifrost-cache-hit-type": "semantic",
					"x-bifrost-dropped-unsupported-tools": "a,b",
					"x-request-id": "upstream-id",
				},
			}),
		);
		const details = run.finish({ usage });
		expect(details.logId).toBeUndefined();
		expect(details.extra_fields).toMatchObject({
			routing_info: { key: "key name" },
			latency: 21,
			upstream_latency: 0,
			cache_debug: { cache_hit: true, hit_type: "semantic" },
			dropped_unsupported_tools: ["a", "b"],
		});
		expect(runSummary(details)).toMatchObject({ used: "provider/served", fallback: true });
	});

	it("keeps metadata and usage from nested failed SSE responses", () => {
		const run = capture();
		run.event({
			type: "response.failed",
			response: { usage, error: { message: "failed" }, extra_fields: { latency: 9 } },
			extra_fields: { upstream_latency: 5 },
		});
		const details = run.finish({ status: "failed" });
		expect(details).toMatchObject({
			status: "failed",
			usage,
			extra_fields: { latency: 9, upstream_latency: 5 },
			errorResponse: { response: { error: { message: "failed" } } },
		});
	});

	it("can inspect network failures before response headers arrive", () => {
		const details = capture().finish(undefined, "offline");
		expect(details.httpStatus).toBeUndefined();
		expect(details).toMatchObject({ status: "failed", errorResponse: "offline", request: { model: "primary/model" } });
	});
});