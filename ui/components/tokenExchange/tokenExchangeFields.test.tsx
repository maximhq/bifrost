import "@/lib/i18n";
import { Form } from "@/components/ui/form";
import type { TokenExchangeConfig } from "@/lib/types/mcp";
import { useForm } from "react-hook-form";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import {
	exchangesAsSSOApplication,
	TokenExchangeFields,
	tokenExchangeProfileFormValues,
	tokenExchangeProfilePayload,
	tokenExchangeUpdatePayload,
} from "./tokenExchangeFields";

describe("tokenExchangeProfilePayload", () => {
	it("sends nothing for the direct profile", () => {
		expect(tokenExchangeProfilePayload(undefined)).toEqual({});
		expect(tokenExchangeProfilePayload({ audience: "a", resource_client_secret: { value: "s" } })).toEqual({});
	});

	it("sends only the secret's settings when the upstream uses a secret", () => {
		const payload = tokenExchangeProfilePayload({
			profile: "id_jag",
			resource: " https://api.example.com ",
			resource_token_endpoint: " https://as.example.com/token ",
			resource_client_id: { value: "bifrost" },
			resource_client_secret: { value: "s" },
			resource_client_auth_method: "client_secret_post",
			resource_key_id: "left-over",
			resource_signing_algorithm: "ES256",
		});
		expect(Object.keys(payload)).toEqual([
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
		expect(payload).toEqual({
			profile: "id_jag",
			resource: "https://api.example.com",
			resource_token_endpoint: "https://as.example.com/token",
			resource_client_id: { value: "bifrost" },
			resource_client_secret: { value: "s" },
			resource_client_auth_method: "client_secret_post",
			resource_private_key: undefined,
			resource_key_id: undefined,
			resource_signing_algorithm: undefined,
			resource_assertion_audience: undefined,
		});
	});

	it("sends only the key's settings when the upstream uses a private key, even with a secret left behind", () => {
		const payload = tokenExchangeProfilePayload({
			profile: "id_jag",
			resource_client_id: { value: "bifrost" },
			resource_client_secret: { value: "s" },
			resource_client_auth_method: "client_secret_basic",
			resource_private_key: { ref: "env.KEY" },
			resource_key_id: " k1 ",
			resource_signing_algorithm: "ES256",
			resource_assertion_audience: " https://as.example.com ",
		});
		expect(payload).toEqual({
			profile: "id_jag",
			resource: undefined,
			resource_token_endpoint: undefined,
			resource_client_id: { value: "bifrost" },
			resource_client_secret: undefined,
			resource_client_auth_method: undefined,
			resource_private_key: { ref: "env.KEY" },
			resource_key_id: "k1",
			resource_signing_algorithm: "ES256",
			resource_assertion_audience: "https://as.example.com",
		});
	});
});

describe("tokenExchangeUpdatePayload", () => {
	it("resends the whole block with a dedicated exchange application", () => {
		const payload = tokenExchangeUpdatePayload(
			{
				audience: " api://jira ",
				use_idp_credentials: false,
				client_id: { value: "<redacted>" },
				client_secret: { value: "" },
				authorization_server_url: " ",
			},
			["read"],
		);
		expect(Object.keys(payload)).toEqual([
			"audience",
			"use_idp_credentials",
			"client_id",
			"client_secret",
			"authorization_server_url",
			"scopes",
		]);
		expect(payload).toEqual({
			audience: "api://jira",
			use_idp_credentials: false,
			client_id: { value: "<redacted>" },
			client_secret: { value: "" },
			authorization_server_url: undefined,
			scopes: ["read"],
		});
		expect(tokenExchangeUpdatePayload({ audience: "a" }, []).client_id).toEqual({ value: "", ref: "" });
	});

	it("sends no exchange client for the identity provider application or id_jag", () => {
		const idp = tokenExchangeUpdatePayload(
			{ audience: "a", use_idp_credentials: true, client_id: { value: "c" }, client_secret: { value: "s" } },
			[],
		);
		expect(idp).toEqual({
			audience: "a",
			use_idp_credentials: true,
			client_id: undefined,
			client_secret: undefined,
			authorization_server_url: undefined,
			scopes: [],
		});
		const jag = tokenExchangeUpdatePayload(
			{ audience: "https://as.example.com", profile: "id_jag", resource_client_id: { value: "b" } },
			[],
		);
		expect(Object.keys(jag).slice(0, 7)).toEqual([
			"audience",
			"use_idp_credentials",
			"client_id",
			"client_secret",
			"authorization_server_url",
			"scopes",
			"profile",
		]);
		expect(jag).toMatchObject({ use_idp_credentials: true, client_id: undefined, profile: "id_jag", resource_client_id: { value: "b" } });
	});
});

describe("exchangesAsSSOApplication", () => {
	it("is true for the identity provider application and for id_jag", () => {
		expect(exchangesAsSSOApplication(undefined)).toBe(false);
		expect(exchangesAsSSOApplication({ use_idp_credentials: false })).toBe(false);
		expect(exchangesAsSSOApplication({ use_idp_credentials: true })).toBe(true);
		expect(exchangesAsSSOApplication({ profile: "id_jag" })).toBe(true);
	});
});

describe("tokenExchangeProfileFormValues", () => {
	it("seeds the upstream authentication from whether a key is stored", () => {
		expect(tokenExchangeProfileFormValues(undefined)).toMatchObject({
			profile: "",
			resource_client_auth_method: "",
			resource_auth_mode: "secret",
		});
		expect(tokenExchangeProfileFormValues({ profile: "id_jag", resource_private_key: { value: "<redacted>" } })).toMatchObject({
			profile: "id_jag",
			resource_auth_mode: "private_key",
		});
	});
});

function Harness({ tokenExchange }: { tokenExchange: Partial<TokenExchangeConfig> }) {
	const form = useForm({ defaultValues: { token_exchange: tokenExchange } });
	return (
		<Form {...form}>
			<TokenExchangeFields
				control={form.control}
				audienceLabel="Audience"
				audienceTestId="audience-input"
				useIdPCredentialsLabel="Exchange application"
				clientIdLabel="Client ID"
				clientIdPlaceholder="client"
				clientIdTestId="client-id-input"
				clientSecretLabel="Client secret"
				clientSecretPlaceholder="secret"
				clientSecretTestId="client-secret-input"
				authServerUrlLabel="Authorization server URL"
				authServerUrlTestId="auth-server-url-input"
				scopes={{ variant: "textarea", value: "", onChange: () => {}, label: "Scopes", testId: "scopes-textarea" }}
			/>
		</Form>
	);
}

describe("TokenExchangeFields", () => {
	it("renders the direct profile with the MCP test IDs", () => {
		const markup = renderToStaticMarkup(<Harness tokenExchange={{ audience: "api://x" }} />);
		for (const testId of [
			"token-exchange-use-idp-credentials-picker-dedicated",
			"token-exchange-use-idp-credentials-picker-idp",
			"client-id-input",
			"client-secret-input",
			"audience-input",
			"auth-server-url-input",
			"scopes-textarea",
		]) {
			expect(markup, testId).toContain(`data-testid="${testId}"`);
		}
		expect(markup).toContain('id="mcp-token-exchange-scopes-label"');
		expect(markup).toContain('aria-labelledby="mcp-token-exchange-scopes-label"');
		expect(markup).not.toContain("token-exchange-resource-client-id-input");
	});

	it("renders the id_jag profile with the MCP test IDs", () => {
		const markup = renderToStaticMarkup(<Harness tokenExchange={{ audience: "https://as.example.com", profile: "id_jag" }} />);
		for (const testId of [
			"token-exchange-profile-direct",
			"token-exchange-profile-id_jag",
			"token-exchange-resource-client-id-input",
			"token-exchange-resource-auth-method-select",
			"token-exchange-resource-client-secret-input",
			"token-exchange-resource-client-auth-method-select",
			"token-exchange-resource-token-endpoint-input",
			"token-exchange-resource-input",
		]) {
			expect(markup, testId).toContain(`data-testid="${testId}"`);
		}
		// id_jag exchanges as the SSO login application, so there is no exchange app to pick.
		expect(markup).not.toContain("token-exchange-use-idp-credentials-picker");
		expect(markup).not.toContain('data-testid="client-id-input"');
	});

	it("uses the MCP placeholders unless others are given", () => {
		const idjag = { audience: "", profile: "id_jag" as const };
		const markup = renderToStaticMarkup(<Harness tokenExchange={idjag} />);
		expect(markup).toContain('placeholder="api://my-mcp-server"');
		expect(markup).toContain(`placeholder="Bifrost&#x27;s client ID registered with the MCP server&#x27;s authorization server"`);

		function OverrideHarness() {
			const form = useForm({ defaultValues: { token_exchange: idjag } });
			return (
				<Form {...form}>
					<TokenExchangeFields
						control={form.control}
						audienceLabel="Audience"
						audienceTestId="audience-input"
						audiencePlaceholder="api://other"
						clientIdLabel="Client ID"
						clientIdPlaceholder="client"
						clientIdTestId="client-id-input"
						clientSecretLabel="Client secret"
						clientSecretPlaceholder="secret"
						clientSecretTestId="client-secret-input"
						authServerUrlLabel="Authorization server URL"
						authServerUrlTestId="auth-server-url-input"
						resourceClientIdPlaceholder="other client"
						scopes={{ variant: "textarea", value: "", onChange: () => {}, label: "Scopes", testId: "scopes-textarea" }}
					/>
				</Form>
			);
		}
		const overridden = renderToStaticMarkup(<OverrideHarness />);
		expect(overridden).toContain('placeholder="api://other"');
		expect(overridden).toContain('placeholder="other client"');
		expect(overridden).not.toContain("my-mcp-server");
	});

	it("applies the field, test ID and DOM id prefixes it is given", () => {
		function PrefixedHarness() {
			const form = useForm({ defaultValues: { exchange: { audience: "https://as.example.com", profile: "id_jag" } } });
			return (
				<Form {...form}>
					<TokenExchangeFields
						control={form.control}
						fieldPrefix="exchange"
						testIdPrefix="other-exchange"
						idPrefix="other-exchange"
						audienceLabel="Audience"
						audienceTestId="audience-input"
						clientIdLabel="Client ID"
						clientIdPlaceholder="client"
						clientIdTestId="client-id-input"
						clientSecretLabel="Client secret"
						clientSecretPlaceholder="secret"
						clientSecretTestId="client-secret-input"
						authServerUrlLabel="Authorization server URL"
						authServerUrlTestId="auth-server-url-input"
						scopes={{ variant: "textarea", value: "", onChange: () => {}, label: "Scopes", testId: "scopes-textarea" }}
					/>
				</Form>
			);
		}
		const markup = renderToStaticMarkup(<PrefixedHarness />);
		// The id_jag fields render only when the profile is read from the prefixed path.
		expect(markup).toContain('data-testid="other-exchange-resource-client-id-input"');
		expect(markup).toContain('data-testid="other-exchange-resource-auth-method-select"');
		expect(markup).toContain('data-testid="other-exchange-profile-id_jag"');
		expect(markup).toContain('id="other-exchange-scopes-label"');
		expect(markup).not.toContain("token-exchange-");
	});

	it("labels the single-line scopes input by its DOM id", () => {
		function InputHarness() {
			const form = useForm({ defaultValues: { token_exchange: { audience: "" } } });
			return (
				<Form {...form}>
					<TokenExchangeFields
						control={form.control}
						audienceLabel="Audience"
						audienceTestId="audience-input"
						clientIdLabel="Client ID"
						clientIdPlaceholder="client"
						clientIdTestId="client-id-input"
						clientSecretLabel="Client secret"
						clientSecretPlaceholder="secret"
						clientSecretTestId="client-secret-input"
						authServerUrlLabel="Authorization server URL"
						authServerUrlTestId="auth-server-url-input"
						scopes={{ variant: "input", value: "", onChange: () => {}, label: "Scopes", testId: "scopes-input" }}
					/>
				</Form>
			);
		}
		const markup = renderToStaticMarkup(<InputHarness />);
		expect(markup).toContain('id="mcp-token-exchange-scopes-field"');
		expect(markup).toContain('for="mcp-token-exchange-scopes-field"');
	});
});