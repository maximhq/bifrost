import type { AgentSecurityScheme, InspectAgentCardResponse } from "@/lib/types/agents";
import { perUserOAuthSecretResendRequired } from "@/lib/types/schemas";
import { describe, expect, it } from "vitest";
import { agentPerUserOAuthFormValues } from "./agentAuthFields";
import { authForRequirement, reseedsPerUserOAuth, seededPerUserOAuth } from "./agentSheet";

function inspected(scheme: AgentSecurityScheme): InspectAgentCardResponse {
	return { capabilities: {}, signature_count: 0, security_schemes: [scheme], security_requirements: [[scheme.name]] };
}

describe("authForRequirement", () => {
	it("asks each caller to sign in for an authorization-code scheme, with only the card's metadata URL so the endpoints are discovered", () => {
		const auth = authForRequirement(
			inspected({
				name: "user",
				type: "oauth2",
				flow: "authorization_code",
				authorization_url: "https://as.example/authorize",
				token_url: "https://as.example/token",
				oauth2_metadata_url: "https://as.example/.well-known/oauth-authorization-server",
				scopes: ["tasks.read"],
			}),
			0,
		);
		expect(auth?.type).toBe("per_user_oauth");
		expect(auth?.per_user_oauth).toEqual({
			authorization_server_metadata_url: "https://as.example/.well-known/oauth-authorization-server",
			authorize_url: undefined,
			token_url: undefined,
			scopes: ["tasks.read"],
		});
		expect(auth?.security_schemes).toEqual(["user"]);
	});

	it("prefills the card's endpoints for an authorization-code scheme without a metadata URL", () => {
		const auth = authForRequirement(
			inspected({
				name: "user",
				type: "oauth2",
				flow: "authorization_code",
				authorization_url: "https://as.example/authorize",
				token_url: "https://as.example/token",
			}),
			0,
		);
		expect(auth?.per_user_oauth).toEqual({
			authorization_server_metadata_url: undefined,
			authorize_url: "https://as.example/authorize",
			token_url: "https://as.example/token",
			scopes: [],
		});
	});

	it.each(["implicit", "device_code"])("cannot serve an OAuth scheme with the %s flow", (flow) => {
		expect(
			authForRequirement(
				inspected({
					name: "user",
					type: "oauth2",
					flow,
					authorization_url: "https://as.example/authorize",
					token_url: "https://as.example/token",
				}),
				0,
			),
		).toBeNull();
	});

	it("asks each caller to sign in for an OpenID Connect scheme, at its discovery document", () => {
		const auth = authForRequirement(
			inspected({
				name: "oidc",
				type: "openIdConnect",
				authorization_url: "https://idp.example/.well-known/openid-configuration",
				openid_connect_url: "https://idp.example/.well-known/openid-configuration",
			}),
			0,
		);
		expect(auth?.type).toBe("per_user_oauth");
		expect(auth?.per_user_oauth?.authorization_server_metadata_url).toBe("https://idp.example/.well-known/openid-configuration");
		expect(auth?.per_user_oauth?.authorize_url).toBeUndefined();
	});

	it("takes another scheme's endpoints as a set and keeps the client entered so far", () => {
		const first = seededPerUserOAuth(
			agentPerUserOAuthFormValues({ client_id: { value: "agent-app", ref: "" }, registration_url: "https://as-a.example/register" }),
			{
				authorize_url: "https://as-a.example/authorize",
				token_url: "https://as-a.example/token",
				scopes: ["a.read"],
			},
		);
		const second = seededPerUserOAuth(first.values, {
			authorization_server_metadata_url: "https://idp-b.example/.well-known/openid-configuration",
		});
		expect(second.values.per_user_oauth).toMatchObject({
			authorization_server_metadata_url: "https://idp-b.example/.well-known/openid-configuration",
			authorize_url: "",
			token_url: "",
			registration_url: "",
			client_id: { value: "agent-app", ref: "" },
		});
		expect(second.scopesText).toBe("");
	});

	it("clears a saved client secret when the card moves the endpoints, so it is entered again", () => {
		const saved = {
			client_id: { value: "agent-app", ref: "" },
			client_secret: { value: "<redacted>", ref: "" },
			authorize_url: "https://as-a.example/authorize",
			token_url: "https://as-a.example/token",
		};
		const moved = seededPerUserOAuth(agentPerUserOAuthFormValues(saved), {
			authorize_url: "https://as-b.example/authorize",
			token_url: "https://as-b.example/token",
		});
		expect(moved.values.per_user_oauth.client_id).toEqual({ value: "agent-app", ref: "" });
		expect(moved.values.per_user_oauth.client_secret?.value ?? "").toBe("");

		const same = seededPerUserOAuth(agentPerUserOAuthFormValues(saved), {
			authorize_url: "https://as-a.example/authorize",
			token_url: "https://as-a.example/token",
		});
		expect(same.values.per_user_oauth.client_secret).toEqual({ value: "<redacted>", ref: "" });
	});

	it("restores the saved client secret when the endpoints return to the saved ones", () => {
		const saved = {
			client_id: { value: "agent-app", ref: "" },
			client_secret: { value: "<redacted>", ref: "" },
			authorize_url: "https://as-a.example/authorize",
			token_url: "https://as-a.example/token",
		};
		const away = seededPerUserOAuth(
			agentPerUserOAuthFormValues(saved),
			{ authorize_url: "https://as-b.example/authorize", token_url: "https://as-b.example/token" },
			saved,
		);
		expect(away.values.per_user_oauth.client_secret?.value ?? "").toBe("");
		const back = seededPerUserOAuth(
			away.values,
			{ authorize_url: "https://as-a.example/authorize", token_url: "https://as-a.example/token" },
			saved,
		);
		expect(back.values.per_user_oauth.client_secret).toEqual({ value: "<redacted>", ref: "" });
		expect(perUserOAuthSecretResendRequired(saved, back.values.per_user_oauth)).toBe(false);

		const entered = seededPerUserOAuth(
			{ per_user_oauth: { ...away.values.per_user_oauth, client_secret: { value: "new-secret", ref: "" } } },
			{ authorize_url: "https://as-a.example/authorize", token_url: "https://as-a.example/token" },
			saved,
		);
		expect(entered.values.per_user_oauth.client_secret).toEqual({ value: "new-secret", ref: "" });
	});

	it("serves a client-credentials scheme with Bifrost's own client", () => {
		const auth = authForRequirement(
			inspected({ name: "service", type: "oauth2", flow: "client_credentials", token_url: "https://as.example/token", scopes: ["a"] }),
			0,
		);
		expect(auth?.type).toBe("oauth");
		expect(auth?.oauth?.token_url).toBe("https://as.example/token");
		expect(auth?.per_user_oauth).toBeUndefined();
	});
});

describe("reseedsPerUserOAuth", () => {
	const perUserOAuth = (names: string[]) => ({
		type: "per_user_oauth" as const,
		per_user_oauth: { scopes: ["a"] },
		security_schemes: names,
	});

	it("refills the form for a new requirement and keeps it when the same one is fetched again", () => {
		expect(reseedsPerUserOAuth({ type: "none" }, perUserOAuth(["user"]), false)).toBe(true);
		expect(reseedsPerUserOAuth(perUserOAuth(["user"]), perUserOAuth(["user"]), false)).toBe(false);
		expect(reseedsPerUserOAuth(perUserOAuth(["user"]), perUserOAuth(["oidc"]), false)).toBe(true);
		expect(reseedsPerUserOAuth(perUserOAuth(["user"]), { type: "headers", security_schemes: ["key"] }, false)).toBe(false);
	});

	it("refills the form from another card even when its requirement has the same name", () => {
		expect(reseedsPerUserOAuth(perUserOAuth(["user"]), perUserOAuth(["user"]), true)).toBe(true);
	});
});