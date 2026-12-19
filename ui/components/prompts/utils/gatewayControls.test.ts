import { describe, it, expect } from "vitest";
import { gatewayRequest, customRequestHeaders, emptyCache, validTTL } from "./gatewayControls";

describe("gateway request controls", () => {
	const cache = { key: " scope ", ttl: " 1h30m ", type: "semantic", threshold: " 0 ", noStore: true } as const;
	it("omits empty controls and incomplete pairs", () => {
		expect(gatewayRequest([{ provider: "openai", model: " " }], emptyCache, true, [])).toMatchObject({ extra: undefined, count: 0 });
	});
	it("keeps fallback order and sends only selected cache headers", () => {
		expect(
			gatewayRequest(
				[
					{ provider: "a", model: " org/model " },
					{ provider: "", model: "missing" },
					{ provider: "b", model: "small" },
				],
				cache,
				true,
				[],
			),
		).toMatchObject({
			count: 7,
			extra: {
				body: { fallbacks: ["a/org/model", "b/small"] },
				headers: {
					"x-bf-cache-key": "scope",
					"x-bf-cache-ttl": "1h30m",
					"x-bf-cache-type": "semantic",
					"x-bf-cache-threshold": "0",
					"x-bf-cache-no-store": "true",
				},
			},
		});
		expect(gatewayRequest([], { ...cache, type: "direct", noStore: false, ttl: "" }, true, ["X-BF-Cache-Key"]).extra).toEqual({
			headers: { "x-bf-cache-type": "direct" },
		});
		expect(gatewayRequest([], cache, false, []).extra).toBeUndefined();
	});
	it.each(["1", "60", "1h30m", ".5s", "1.25ms", "1µs", "100ns"])("accepts %s", (ttl) => expect(validTTL(ttl)).toBe(true));
	it.each(["0", "-1", "0s", "1.5", "5min", "1h 30m", "1s!", "1d", "9223372037", "0.01ns"])("rejects %s", (ttl) => {
		expect(gatewayRequest([], { ...emptyCache, ttl }, true, [])).toMatchObject({ invalidTTL: true, extra: undefined });
	});
	it.each(["NaN", "Infinity", "1.1", "-0.1", "0x1", "2%"])("omits invalid threshold %s", (threshold) => {
		const result = gatewayRequest([], { ...emptyCache, type: "semantic", threshold }, true, []);
		expect(result.invalidThreshold).toBe(true);
		expect(result.extra?.headers).toEqual({ "x-bf-cache-type": "semantic" });
	});
	it("normalizes names and protects required, managed and reserved headers", () => {
		const rows = [
			" X-BF-eh-test ",
			"x-bf-eh-test",
			"X-Required",
			"X-BF-cache-ttl",
			" Content-Type",
			"AUTHORIZATION",
			"x-bf-api-key-id",
			"bad name",
			"",
		].map((name) => ({ name, value: " test " }));
		expect(customRequestHeaders([...rows, { name: "empty", value: " " }], ["x-required"])).toEqual({
			headers: { "x-bf-eh-test": "test" },
			errors: [undefined, "duplicate", "duplicate", "duplicate", "reserved", "reserved", "reserved", "invalid", undefined, undefined],
		});
	});
});