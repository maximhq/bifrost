import { describe, expect, it } from "vitest";
import { invalidForwardHeader, networkConfigSchema, networkFormConfigSchema, parseForwardHeaders } from "./schemas";
import { NetworkConfigSchema } from "../schemas/providerForm";

const base = { default_request_timeout_in_seconds: 30, max_retries: 0, retry_backoff_initial: 500, retry_backoff_max: 5000 };

describe("network_config.forward_headers", () => {
	it("splits, trims, lowercases and drops empty entries", () => {
		expect(parseForwardHeaders(" X-Team-Id, ,x-tenant-* ,")).toEqual(["x-team-id", "x-tenant-*"]);
		expect(parseForwardHeaders(undefined)).toEqual([]);
	});

	it("refuses what the gateway refuses", () => {
		for (const name of [
			"*",
			"authorization",
			"api-key",
			"cookie",
			"x-bf-vk",
			"x-bf-*",
			"x-*-id",
			"bad name",
			"x:y",
			"content-type",
			"Content-Encoding",
			"accept-encoding",
			"accept",
			"expect",
			"range",
		]) {
			expect(invalidForwardHeader(parseForwardHeaders(name)), name).toBeDefined();
		}
	});

	it("refuses the WebSocket, origin and gateway token names the gateway refuses", () => {
		for (const name of [
			"origin",
			"a2a-notification-token",
			"x-amz-security-token",
			"X-Amz-Security-Token",
			"sec-websocket-protocol",
			"Sec-WebSocket-Key",
			"sec-websocket-*",
			"sec-websocket-p*",
			"x-bifrost-temp-token",
			"x-bifrost-*",
		]) {
			expect(invalidForwardHeader(parseForwardHeaders(name)), name).toBeDefined();
		}
		expect(invalidForwardHeader(["sec-*", "sec-ch-ua", "orig*", "x-bif*", "auth*"])).toBeUndefined();
	});

	it("refuses non-ASCII names even when lowercasing would fold them to ASCII, as the gateway does", () => {
		for (const name of ["x-team-\u212a", "\u212a-*", "x-\u0130d", "x-t\u00e9am", "x-team-\u212aey*", "X-TEAM-\u212a"]) {
			expect(invalidForwardHeader(parseForwardHeaders(name)), name).toBeDefined();
		}
		expect(invalidForwardHeader(parseForwardHeaders("X-Team-Id, x-tenant-*"))).toBeUndefined();
	});

	it("accepts exact names and trailing prefixes, including ones a credential would match", () => {
		expect(invalidForwardHeader(["x-team-id", "x-tenant-*", "auth*", "x-*", "openai-project"])).toBeUndefined();
	});

	it("reports an inline error on the field and passes an empty input", () => {
		const bad = networkFormConfigSchema.safeParse({ ...base, forward_headers: "x-team-id, authorization" });
		expect(bad.success).toBe(false);
		expect(bad.error?.issues[0].path).toEqual(["forward_headers"]);
		expect(networkFormConfigSchema.safeParse({ ...base, forward_headers: "" }).success).toBe(true);
		expect(networkFormConfigSchema.safeParse({ ...base }).success).toBe(true);
	});

	it("keeps forward_headers when a saved provider config is parsed", () => {
		const saved = { ...base, forward_headers: ["x-team-id", "x-tenant-*"] };
		expect(networkConfigSchema.parse(saved).forward_headers).toEqual(["x-team-id", "x-tenant-*"]);
		expect(NetworkConfigSchema.parse(saved).forward_headers).toEqual(["x-team-id", "x-tenant-*"]);
		expect(networkConfigSchema.parse(base).forward_headers).toBeUndefined();
	});
});