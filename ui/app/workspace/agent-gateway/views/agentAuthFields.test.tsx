import "@/lib/i18n";
import type { AgentUpstreamAuth } from "@/lib/types/agents";
import {
	type AgentPerUserOAuthForm,
	type AgentTokenExchangeForm,
	agentPerUserOAuthFormSchema,
	agentTokenExchangeFormSchema,
} from "@/lib/types/schemas";
import { zodResolver } from "@hookform/resolvers/zod";
import { useForm } from "react-hook-form";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import {
	AgentPerUserOAuthFields,
	AgentTokenExchangeFields,
	AuthFields,
	agentExternalBaseUrl,
	agentPerUserOAuthFormValues,
	agentPerUserOAuthPayload,
	agentTokenExchangeFormValues,
	agentTokenExchangePayload,
	canForwardedCredentialOverrideAuth,
	normalizeAuth,
	offersTokenExchange,
} from "./agentAuthFields";

// Radix renders select options only once opened in a browser; render them inline
// so server-rendered assertions can see which types are offered.
vi.mock("@/components/ui/select", () => ({
	Select: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
	SelectTrigger: ({ children, ...props }: { children: React.ReactNode }) => <div {...props}>{children}</div>,
	SelectValue: () => null,
	SelectContent: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
	SelectItem: ({ children, value, ...props }: { children: React.ReactNode; value: string }) => (
		<div data-value={value} {...props}>
			{children}
		</div>
	),
}));

const tokenExchange = {
	audience: "api://agent",
	use_idp_credentials: false,
	client_id: { value: "<REDACTED>", ref: "" },
	client_secret: { value: "<REDACTED>", ref: "" },
	scopes: ["read"],
};

describe("normalizeAuth", () => {
	it("keeps token_exchange only for the token_exchange type", () => {
		expect(normalizeAuth({ type: "token_exchange", headers: {}, token_exchange: tokenExchange })).toEqual({
			type: "token_exchange",
			headers: undefined,
			oauth: undefined,
			token_exchange: tokenExchange,
			security_schemes: undefined,
			advanced: undefined,
			tls: undefined,
		});
		expect(
			normalizeAuth({ type: "headers", headers: { Authorization: { value: "x" } }, token_exchange: tokenExchange })?.token_exchange,
		).toBeUndefined();
		expect(normalizeAuth({ type: "none", token_exchange: tokenExchange })).toBeUndefined();
	});
});

describe("agentTokenExchangePayload", () => {
	it("sends the whole block in the shared key order with masked secrets as received", () => {
		const payload = agentTokenExchangePayload(agentTokenExchangeFormValues(tokenExchange), "read, offline_access");
		expect(Object.keys(payload)).toEqual([
			"audience",
			"use_idp_credentials",
			"client_id",
			"client_secret",
			"authorization_server_url",
			"scopes",
		]);
		expect(payload).toEqual({
			audience: "api://agent",
			use_idp_credentials: false,
			client_id: { value: "<REDACTED>", ref: "" },
			client_secret: { value: "<REDACTED>", ref: "" },
			authorization_server_url: undefined,
			scopes: ["read", "offline_access"],
		});
	});

	it("sends the id_jag fields and no exchange application for Cross App Access", () => {
		const payload = agentTokenExchangePayload(
			agentTokenExchangeFormValues({
				audience: "https://as.example.com",
				profile: "id_jag",
				resource_client_id: { value: "bifrost" },
				resource_client_secret: { value: "<REDACTED>" },
			}),
			"",
		);
		expect(Object.keys(payload).slice(0, 7)).toEqual([
			"audience",
			"use_idp_credentials",
			"client_id",
			"client_secret",
			"authorization_server_url",
			"scopes",
			"profile",
		]);
		expect(payload).toMatchObject({
			use_idp_credentials: true,
			client_id: undefined,
			scopes: [],
			profile: "id_jag",
			resource_client_id: { value: "bifrost" },
			resource_client_secret: { value: "<REDACTED>" },
		});
	});
});

describe("agentTokenExchangeFormSchema", () => {
	it("validates the block with the shared token exchange schema", () => {
		expect(agentTokenExchangeFormSchema.safeParse(agentTokenExchangeFormValues(tokenExchange)).success).toBe(true);

		const missingAudience = agentTokenExchangeFormSchema.safeParse(agentTokenExchangeFormValues());
		expect(missingAudience.success).toBe(false);
		expect(missingAudience.error?.issues.map((issue) => issue.path.join("."))).toEqual([
			"token_exchange.audience",
			"token_exchange.client_id",
		]);

		const idjag = agentTokenExchangeFormSchema.safeParse(
			agentTokenExchangeFormValues({ audience: "https://as.example.com", profile: "id_jag" }),
		);
		expect(idjag.error?.issues.map((issue) => issue.path.join("."))).toEqual(["token_exchange.resource_client_id"]);

		const noClient = agentTokenExchangeFormSchema.safeParse(agentTokenExchangeFormValues({ audience: "api://planner" }));
		expect(noClient.error?.issues.map((issue) => [issue.path.join("."), issue.message])).toEqual([
			["token_exchange.client_id", "Exchange client ID is required for token exchange"],
		]);
		for (const blank of [{ value: "  " }, { ref: "  " }]) {
			const whitespace = agentTokenExchangeFormSchema.safeParse(
				agentTokenExchangeFormValues({ audience: "api://planner", client_id: blank }),
			);
			expect(
				whitespace.error?.issues.map((issue) => issue.path.join(".")),
				JSON.stringify(blank),
			).toEqual(["token_exchange.client_id"]);
		}
		const ssoApp = agentTokenExchangeFormValues({ audience: "api://planner", use_idp_credentials: true });
		expect(agentTokenExchangeFormSchema.safeParse(ssoApp).success).toBe(true);
	});
});

describe("offersTokenExchange", () => {
	it("is offered only by enterprise builds with an identity provider, or for a stored token exchange", () => {
		const headers: AgentUpstreamAuth = { type: "headers" };
		expect(offersTokenExchange(headers, false, false)).toBe(false);
		expect(offersTokenExchange(headers, false, true)).toBe(false);
		expect(offersTokenExchange(headers, true, false)).toBe(false);
		expect(offersTokenExchange(headers, true, true)).toBe(true);
		expect(offersTokenExchange({ type: "token_exchange" }, false, false)).toBe(true);
	});
});

describe("canForwardedCredentialOverrideAuth", () => {
	it("refuses the override for the caller-bound types only", () => {
		expect(canForwardedCredentialOverrideAuth({ type: "token_exchange" })).toBe(false);
		expect(canForwardedCredentialOverrideAuth({ type: "per_user_oauth" })).toBe(false);
		expect(canForwardedCredentialOverrideAuth({ type: "headers" })).toBe(true);
		expect(canForwardedCredentialOverrideAuth({ type: "oauth" })).toBe(true);
	});
});

describe("per-user OAuth", () => {
	it("keeps per_user_oauth only for the per_user_oauth type", () => {
		const config = { authorize_url: "https://as.example/authorize" };
		expect(normalizeAuth({ type: "per_user_oauth", per_user_oauth: config })?.per_user_oauth).toEqual(config);
		expect(normalizeAuth({ type: "headers", per_user_oauth: config })?.per_user_oauth).toBeUndefined();
	});

	it("sends the entered fields only, with masked secrets as received", () => {
		const values = agentPerUserOAuthFormValues({
			authorization_server_metadata_url: "https://as.example/.well-known/oauth-authorization-server",
			client_id: { value: "agent-app", ref: "" },
			client_secret: { value: "<REDACTED>", ref: "" },
		});
		expect(agentPerUserOAuthPayload(values, "tasks.read, tasks.write")).toEqual({
			authorization_server_metadata_url: "https://as.example/.well-known/oauth-authorization-server",
			authorize_url: undefined,
			token_url: undefined,
			registration_url: undefined,
			resource: undefined,
			client_id: { value: "agent-app", ref: "" },
			client_secret: { value: "<REDACTED>", ref: "" },
			scopes: ["tasks.read", "tasks.write"],
			use_client_metadata_document: undefined,
		});
		expect(agentPerUserOAuthPayload(agentPerUserOAuthFormValues(), "")).toEqual({
			authorization_server_metadata_url: undefined,
			authorize_url: undefined,
			token_url: undefined,
			registration_url: undefined,
			resource: undefined,
			client_id: undefined,
			client_secret: undefined,
			scopes: undefined,
			use_client_metadata_document: undefined,
		});
	});

	it("sends no client ID or secret when Bifrost registers through its client metadata document", () => {
		const values = agentPerUserOAuthFormValues({
			client_id: { value: "<REDACTED>", ref: "" },
			client_secret: { value: "<REDACTED>", ref: "" },
			use_client_metadata_document: true,
		});
		const payload = agentPerUserOAuthPayload(values, "");
		expect(payload.client_id).toBeUndefined();
		expect(payload.client_secret).toBeUndefined();
		expect(payload.use_client_metadata_document).toBe(true);
	});

	it("warns that saving asks callers to sign in again only when asked to", () => {
		expect(renderToStaticMarkup(<PerUserOAuthHarness externalBaseUrl="" showReauthWarning />)).toContain(
			'data-testid="agent-runtime-per-user-oauth-reauth-warning"',
		);
		expect(renderToStaticMarkup(<PerUserOAuthHarness externalBaseUrl="" />)).not.toContain("reauth-warning");
	});

	it("refuses a client secret without a client ID and a URL that is not HTTP", () => {
		const values = agentPerUserOAuthFormValues({ client_secret: { value: "secret", ref: "" }, token_url: "ftp://as.example/token" });
		const result = agentPerUserOAuthFormSchema.safeParse(values);
		expect(result.success).toBe(false);
		expect(result.error?.issues.map((issue) => issue.path.join("."))).toEqual(["per_user_oauth.token_url", "per_user_oauth.client_id"]);
		expect(agentPerUserOAuthFormSchema.safeParse(agentPerUserOAuthFormValues()).success).toBe(true);
	});

	it("does not check the client fields the client metadata document leaves out", () => {
		const values = agentPerUserOAuthFormValues({ client_secret: { value: "secret", ref: "" }, use_client_metadata_document: true });
		expect(agentPerUserOAuthFormSchema.safeParse(values).success).toBe(true);
	});

	it("shows the redirect URI to register, or asks for the external URL", () => {
		expect(renderToStaticMarkup(<PerUserOAuthHarness externalBaseUrl="https://gateway.example" />)).toContain(
			"https://gateway.example/api/oauth/callback",
		);
		const unset = renderToStaticMarkup(<PerUserOAuthHarness externalBaseUrl="" />);
		expect(unset).toContain('data-testid="agent-runtime-per-user-oauth-no-external-url"');
		expect(unset).not.toContain("/api/oauth/callback");
	});

	it("is offered only when its fields are given", () => {
		const without = renderToStaticMarkup(<AuthFields value={{ type: "none" }} onChange={() => {}} testIdPrefix="agent-runtime-auth" />);
		expect(without).not.toContain("agent-runtime-auth-type-option-per_user_oauth");
		const offered = renderToStaticMarkup(
			<AuthFields value={{ type: "none" }} onChange={() => {}} testIdPrefix="agent-runtime-auth" perUserOAuthFields={<span />} />,
		);
		expect(offered).toContain('data-testid="agent-runtime-auth-type-option-per_user_oauth"');
	});
});

function PerUserOAuthHarness({ externalBaseUrl, showReauthWarning }: { externalBaseUrl: string; showReauthWarning?: boolean }) {
	const form = useForm<AgentPerUserOAuthForm>({
		resolver: zodResolver(agentPerUserOAuthFormSchema),
		defaultValues: agentPerUserOAuthFormValues(),
	});
	return (
		<AgentPerUserOAuthFields
			form={form}
			scopesText=""
			onScopesTextChange={() => {}}
			externalBaseUrl={externalBaseUrl}
			showReauthWarning={showReauthWarning}
		/>
	);
}

function TokenExchangeHarness({ values, showEvictWarning }: { values: AgentTokenExchangeForm; showEvictWarning?: boolean }) {
	const form = useForm<AgentTokenExchangeForm>({ resolver: zodResolver(agentTokenExchangeFormSchema), defaultValues: values });
	return (
		<AgentTokenExchangeFields
			form={form}
			scopesText=""
			onScopesTextChange={() => {}}
			isEntraIdp={false}
			showEvictWarning={showEvictWarning}
		/>
	);
}

describe("AuthFields", () => {
	it("offers token exchange only when its fields are given", () => {
		const without = renderToStaticMarkup(<AuthFields value={{ type: "none" }} onChange={() => {}} testIdPrefix="agent-runtime-auth" />);
		expect(without).toContain('data-testid="agent-runtime-auth-type-option-oauth"');
		expect(without).not.toContain("agent-runtime-auth-type-option-token_exchange");

		const offered = renderToStaticMarkup(
			<AuthFields value={{ type: "none" }} onChange={() => {}} testIdPrefix="agent-runtime-auth" tokenExchangeFields={<span />} />,
		);
		expect(offered).toContain('data-testid="agent-runtime-auth-type-option-token_exchange"');
	});

	it("renders the token exchange fields with the agent test IDs and wording", () => {
		const markup = renderToStaticMarkup(
			<AuthFields
				value={{ type: "token_exchange" }}
				onChange={() => {}}
				tokenExchangeFields={
					<TokenExchangeHarness values={agentTokenExchangeFormValues({ audience: "https://as.example.com", profile: "id_jag" })} />
				}
			/>,
		);
		for (const testId of [
			"agent-runtime-token-exchange-profile-id_jag",
			"agent-runtime-token-exchange-audience-input",
			"agent-runtime-token-exchange-authorization-server-url-input",
			"agent-runtime-token-exchange-resource-client-id-input",
			"agent-runtime-token-exchange-resource-client-secret-input",
			"agent-runtime-token-exchange-scopes-input",
		]) {
			expect(markup, testId).toContain(`data-testid="${testId}"`);
		}
		expect(markup).toContain('id="agent-runtime-token-exchange-scopes-field"');
		expect(markup).toContain('placeholder="api://my-agent"');
		expect(markup).toContain("registered with the agent&#x27;s authorization server");
		expect(markup).not.toContain("MCP");
	});

	it("warns that saving evicts the agent's cached tokens only when asked to", () => {
		const values = agentTokenExchangeFormValues(tokenExchange);
		const warning = "Saving this agent evicts every cached exchanged token for it";
		expect(renderToStaticMarkup(<TokenExchangeHarness values={values} showEvictWarning />)).toContain(warning);
		expect(renderToStaticMarkup(<TokenExchangeHarness values={values} />)).not.toContain(warning);
	});

	it("offers the identity-provider audience help only for the direct profile", () => {
		const helpIcons = (values: AgentTokenExchangeForm) =>
			renderToStaticMarkup(<TokenExchangeHarness values={values} />).split("cursor-help").length - 1;
		const direct = helpIcons(agentTokenExchangeFormValues({ audience: "api://planner" }));
		const idjag = helpIcons(agentTokenExchangeFormValues({ audience: "https://as.example.com", profile: "id_jag" }));
		expect(direct - idjag).toBe(1);
	});
});

describe("agentExternalBaseUrl", () => {
	it("is the configured URL without a trailing slash", () => {
		expect(agentExternalBaseUrl({ value: "https://gateway.example/", ref: "", type: "plain_text" })).toBe("https://gateway.example");
	});

	it("is the reference of an env or vault value that resolved", () => {
		expect(agentExternalBaseUrl({ value: "http****", ref: "env.A2A_URL", type: "env" })).toBe("env.A2A_URL");
		expect(agentExternalBaseUrl({ value: "http****", ref: "vault.gateway/url", type: "vault" })).toBe("vault.gateway/url");
	});

	it("is empty when the value is unset or does not resolve", () => {
		expect(agentExternalBaseUrl(undefined)).toBe("");
		expect(agentExternalBaseUrl({ value: "", ref: "", type: "plain_text" })).toBe("");
		expect(agentExternalBaseUrl({ value: "", ref: "env.A2A_URL", type: "env" })).toBe("");
	});
});