import type { CreateMCPClientRequest } from "@/lib/types/mcp";
import { describe, expect, it } from "vitest";
import { buildMCPClientPayload, type MCPClientFormSatellites } from "./mcpClientFormFields";

function tokenExchangePayload(tokenExchange: CreateMCPClientRequest["token_exchange"], scopesText = "") {
	const satellites = {
		argsText: "",
		envVars: {},
		scopesText: "",
		tokenExchangeScopesText: scopesText,
		resourceText: "",
		perUserHeaderKeys: [],
		authScope: "shared",
		openapi: { preview: null, schemeHeaders: {} },
	} as unknown as MCPClientFormSatellites;
	const data = {
		name: "jira",
		connection_type: "http",
		connection_string: { value: "https://mcp.example.com" },
		auth_type: "token_exchange",
		token_exchange: tokenExchange,
	} as unknown as CreateMCPClientRequest;
	return buildMCPClientPayload(data, satellites).token_exchange;
}

describe("buildMCPClientPayload token_exchange", () => {
	it("sends a dedicated exchange application with its client", () => {
		const payload = tokenExchangePayload(
			{
				audience: " api://jira ",
				client_id: { value: "exchange" },
				client_secret: { value: "s" },
				authorization_server_url: " https://idp.example.com ",
			},
			"read, write",
		);
		expect(Object.keys(payload ?? {})).toEqual([
			"audience",
			"use_idp_credentials",
			"client_id",
			"client_secret",
			"scopes",
			"authorization_server_url",
		]);
		expect(payload).toEqual({
			audience: "api://jira",
			use_idp_credentials: undefined,
			client_id: { value: "exchange" },
			client_secret: { value: "s" },
			scopes: ["read", "write"],
			authorization_server_url: "https://idp.example.com",
		});
	});

	it("drops an empty secret but keeps an env or vault reference", () => {
		expect(tokenExchangePayload({ audience: "a", client_id: { value: "c" }, client_secret: { value: "" } })?.client_secret).toBeUndefined();
		const env = { value: "", ref: "env.SECRET", type: "env" } as const;
		expect(tokenExchangePayload({ audience: "a", client_id: { value: "c" }, client_secret: env })?.client_secret).toEqual(env);
		expect(tokenExchangePayload({ audience: "a" })?.client_id).toEqual({ value: "", ref: "" });
	});

	it("sends no exchange client for the identity provider application", () => {
		const payload = tokenExchangePayload({
			audience: "api://jira",
			use_idp_credentials: true,
			client_id: { value: "exchange" },
			client_secret: { value: "s" },
		});
		expect(payload).toEqual({
			audience: "api://jira",
			use_idp_credentials: true,
			client_id: undefined,
			client_secret: undefined,
			scopes: undefined,
			authorization_server_url: undefined,
		});
	});

	it("appends the id_jag fields and exchanges as the SSO application", () => {
		const payload = tokenExchangePayload({
			audience: "https://as.example.com",
			client_id: { value: "left-over" },
			profile: "id_jag",
			resource_client_id: { value: "bifrost" },
			resource_client_secret: { value: "s" },
		});
		expect(Object.keys(payload ?? {})).toEqual([
			"audience",
			"use_idp_credentials",
			"client_id",
			"client_secret",
			"scopes",
			"authorization_server_url",
			"profile",
			"resource",
			"resource_token_endpoint",
			"resource_client_id",
			"resource_client_secret",
			"resource_client_auth_method",
			"resource_private_key",
			"resource_key_id",
			"resource_signing_algorithm",
			"resource_assertion_audience",
		]);
		expect(payload).toMatchObject({
			use_idp_credentials: true,
			client_id: undefined,
			client_secret: undefined,
			profile: "id_jag",
			resource_client_id: { value: "bifrost" },
			resource_client_secret: { value: "s" },
		});
	});
});