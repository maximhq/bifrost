import { describe, expect, it } from "vitest";

import {
	bifrostUrlSchema,
	coreConfigSchema,
	mcpClientDescriptionIssue,
	mcpClientUpdateSchema,
	mcpOpenAPIConfigSchema,
	normalizeMCPClientDescription,
	openAPIUrlSchema,
} from "./schemas";

describe("openapi_config schemas", () => {
	// An update merges onto the stored block, so it may carry only the fields
	// being changed, such as a rotated credential, with no spec source.
	it("accepts a credential-only openapi_config on update", () => {
		const result = mcpClientUpdateSchema.safeParse({
			name: "petstore",
			openapi_config: { security_credentials: { ApiKeyAuth: { value: { value: "rotated", ref: "" } } } },
		});
		expect(result.success, JSON.stringify(result.error?.issues)).toBe(true);
	});
	it("still requires a spec source on create", () => {
		const result = mcpOpenAPIConfigSchema.safeParse({ base_url: "https://api.example.com" });
		expect(result.success).toBe(false);
		expect(result.error?.issues[0]?.path).toEqual(["spec"]);
	});
	it("rejects URLs that only look like http(s)", () => {
		for (const bad of ["https://bad host", "https://", "http://a b/x"]) {
			expect(mcpOpenAPIConfigSchema.safeParse({ spec_url: bad }).success, bad).toBe(false);
			expect(mcpOpenAPIConfigSchema.safeParse({ spec: "x", base_url: bad }).success, bad).toBe(false);
		}
		expect(mcpOpenAPIConfigSchema.safeParse({ spec_url: "http://127.0.0.1:8080/openapi.json" }).success).toBe(true);
		expect(mcpOpenAPIConfigSchema.safeParse({ spec: "x", base_url: "https://api.example.com/v1" }).success).toBe(true);
	});
});

// The client settings form checks bifrost_url and openapi_url with the same rules as
// configstore.ValidatePublicBaseURL and configstore.ValidateOpenAPIURL.
describe("Bifrost MCP URL settings", () => {
	const plain = (value: string) => ({ value, ref: "", type: "plain_text" as const });

	it.each([
		["", true],
		["https://bifrost.example.com", true],
		["http://localhost:8080/bifrost", true],
		["bifrost.example.com", false],
		["ftp://bifrost.example.com", false],
		[" https://bifrost.example.com", false],
		["https://user:pass@bifrost.example.com", false],
		["https://bifrost.example.com/?x=1", false],
		["https://bifrost.example.com/?", false],
		["https://bifrost.example.com/#top", false],
		["https://bifrost.example.com/" + "a".repeat(512), false],
		["HTTPS://bifrost.example.com", true],
		["https://@bifrost.example.com", false],
		["https:bifrost.example.com", false],
		["https:///bifrost.example.com", false],
		["https:\\\\bifrost.example.com", false],
		["https://bifrost\\example.com", false],
		["https://bifrost.exa\nmple.com", false],
		["https://bifrost.example.com/" + "é".repeat(240), true],
		["https://bifrost.example.com/" + "é".repeat(250), false],
	])("bifrost_url %j accepted: %s", (value, ok) => {
		expect(bifrostUrlSchema.safeParse(plain(value)).success).toBe(ok);
	});

	it("leaves env and vault references to the server", () => {
		expect(bifrostUrlSchema.safeParse({ value: "", ref: "env.BIFROST_URL", type: "env" }).success).toBe(true);
		expect(bifrostUrlSchema.safeParse({ value: "", ref: "secret/bifrost#url", type: "vault" }).success).toBe(true);
	});

	it("is part of the client config schema", () => {
		expect(coreConfigSchema.shape.bifrost_url.safeParse(undefined).success).toBe(true);
		expect(coreConfigSchema.shape.bifrost_url.safeParse(plain("not a url")).success).toBe(false);
	});

	it.each([
		["", true],
		["  ", true],
		["https://mirror.internal/openapi.json", true],
		["specs/openapi.json", true],
		["./specs/../openapi.json", true],
		["specs/..", true],
		["/etc/bifrost/openapi.json", false],
		["../openapi.json", false],
		["specs/../../openapi.json", false],
		["..", false],
		["file:///etc/openapi.json", false],
		["https://", false],
		["specs/" + "a".repeat(2048), false],
		["https:///openapi.json", false],
		["https://@mirror.internal/openapi.json", true],
		["https://mirror\\internal/openapi.json", false],
		["https://mirror.inter\tnal/openapi.json", false],
		["specs/" + "é".repeat(1020), true],
		["specs/" + "é".repeat(1022), false],
	])("openapi_url %j accepted: %s", (value, ok) => {
		expect(openAPIUrlSchema.safeParse(value).success).toBe(ok);
	});
});

describe("mcpClientUpdateSchema description", () => {
	it.each([
		["Dashboards, alerts, Prometheus and Loki queries", true],
		["", true],
		["a".repeat(200), true],
		["a".repeat(201), false],
		["é".repeat(200), true],
		["é".repeat(201), false],
		["Dashboards\nalerts", false],
		["Dashboards\talerts", false],
		["Dashboards\u2028alerts", false],
	])("description %j accepted: %s", (description, ok) => {
		expect(mcpClientUpdateSchema.safeParse({ name: "grafana", description }).success).toBe(ok);
	});
	it("trims surrounding whitespace", () => {
		expect(mcpClientUpdateSchema.parse({ name: "grafana", description: "  Dashboards  " }).description).toBe("Dashboards");
	});
	// The server trims Go's whitespace set (U+0085 included) before checking, so the form does too.
	it.each([
		["\nDashboards\r\n", "Dashboards"],
		["\u0085Dashboards\u0085", "Dashboards"],
		["\u00a0" + "a".repeat(200) + "\u00a0", "a".repeat(200)],
	])("description %j is stored as the server stores it", (description, stored) => {
		expect(mcpClientUpdateSchema.parse({ name: "grafana", description }).description).toBe(stored);
		expect(normalizeMCPClientDescription(description)).toBe(stored);
		expect(mcpClientDescriptionIssue(description)).toBeNull();
	});
	// A long run of whitespace inside the text is scanned once, not retried from every position.
	it("trims around a long internal run of whitespace in linear time", () => {
		const description = "a" + " ".repeat(100_000) + "b";
		const start = performance.now();
		expect(normalizeMCPClientDescription(" " + description + " ")).toBe(description);
		expect(performance.now() - start).toBeLessThan(200);
	});
	it("keeps an explicit clear", () => {
		expect(mcpClientUpdateSchema.parse({ name: "grafana", description: "" }).description).toBe("");
		expect(mcpClientDescriptionIssue("")).toBeNull();
	});
	it("names why a description is refused", () => {
		expect(mcpClientDescriptionIssue(" " + "a".repeat(201) + " ")).toBe("tooLong");
		expect(mcpClientDescriptionIssue("Dashboards\nalerts")).toBe("notOneLine");
	});
});