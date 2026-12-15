import { describe, expect, it } from "vitest";
import {
	agentIdPClientIdSchema,
	awsSigV4Issues,
	awsSigV4ReservedHeader,
	clientCredentialsIssues,
	clientCredentialsResendRequired,
	hasPrivateKeySettingsWithoutKey,
	hasSendMethodWithoutSecret,
	idjagUpstreamAuth,
	mcpClientUpdateSchema,
	perUserOAuthSecretResendRequired,
	resourceCredentialResendRequired,
} from "./schemas";

const masked = { value: "<redacted>" };
const saved = {
	audience: "https://as.example.com",
	resource_token_endpoint: "https://as.example.com/token",
	resource_assertion_audience: "",
	resource_client_secret: masked,
};

describe("resourceCredentialResendRequired", () => {
	it("asks for the saved secret again when the target changes", () => {
		for (const edit of [
			{ audience: "https://evil.example.com" },
			{ resource_token_endpoint: "https://evil.example.com/token" },
			{ resource_assertion_audience: "https://as.example.com" },
		]) {
			expect(resourceCredentialResendRequired(saved, { ...saved, ...edit }), JSON.stringify(edit)).toBe("resource_client_secret");
		}
	});

	it("asks for a saved private key the same way", () => {
		const keyed = { ...saved, resource_client_secret: undefined, resource_private_key: masked };
		expect(resourceCredentialResendRequired(keyed, { ...keyed, audience: "https://evil.example.com" })).toBe("resource_private_key");
	});

	it("accepts a re-entered secret, a reference, or an unchanged target", () => {
		const moved = { ...saved, audience: "https://new.example.com" };
		expect(resourceCredentialResendRequired(saved, { ...moved, resource_client_secret: { value: "new-secret" } })).toBeUndefined();
		expect(resourceCredentialResendRequired(saved, { ...moved, resource_client_secret: { value: "", ref: "env.SECRET" } })).toBeUndefined();
		expect(resourceCredentialResendRequired(saved, { ...saved, audience: " https://as.example.com " })).toBeUndefined();
		expect(resourceCredentialResendRequired(saved, saved)).toBeUndefined();
	});

	it("never asks again for a credential kept as an env or vault reference", () => {
		// The API returns a reference with its resolved value masked; the server keeps the reference.
		const referenced = { ...saved, resource_client_secret: { value: "<redacted>", ref: "env.UPSTREAM_SECRET", type: "env" } };
		expect(resourceCredentialResendRequired(referenced, { ...referenced, audience: "https://new.example.com" })).toBeUndefined();
		const keyRef = {
			...saved,
			resource_client_secret: undefined,
			resource_private_key: { value: "<redacted>", ref: "vault.keys/upstream", type: "vault" },
		};
		expect(resourceCredentialResendRequired(keyRef, { ...keyRef, audience: "https://new.example.com" })).toBeUndefined();
	});
});

describe("upstream client authentication checks", () => {
	it("check the id_jag profile only", () => {
		const direct = { profile: "", resource_auth_mode: "private_key" };
		expect(idjagUpstreamAuth(direct)).toBeUndefined();
		expect(hasPrivateKeySettingsWithoutKey(idjagUpstreamAuth(direct))).toBe(false);
		expect(hasPrivateKeySettingsWithoutKey(idjagUpstreamAuth({ ...direct, profile: "id_jag" }))).toBe(true);
		expect(hasSendMethodWithoutSecret(idjagUpstreamAuth({ profile: "id_jag", resource_client_auth_method: "client_secret_post" }))).toBe(
			true,
		);
	});
});

describe("token_exchange validation", () => {
	const issues = (tokenExchange: Record<string, unknown>) => {
		const result = mcpClientUpdateSchema.safeParse({ name: "jira", token_exchange: tokenExchange });
		return (result.error?.issues ?? [])
			.filter((i) => i.path[0] === "token_exchange")
			.map((i) => ({ path: i.path.join("."), message: i.message }));
	};

	it("requires an audience and an http(s) authorization server URL", () => {
		expect(issues({ audience: " ", authorization_server_url: "ftp://idp.example.com" })).toEqual([
			{ path: "token_exchange.audience", message: "Audience is required" },
			{ path: "token_exchange.authorization_server_url", message: "Authorization Server URL must start with http:// or https://" },
		]);
		expect(issues({ audience: "api://jira", authorization_server_url: "https://idp.example.com" })).toEqual([]);
	});

	it("checks the id_jag fields only with the id_jag profile, in order", () => {
		const idjag = {
			audience: "https://as.example.com",
			resource_token_endpoint: "http://as.example.com/token",
			resource_assertion_audience: "http://as.example.com",
			resource_client_secret: { value: "s" },
			resource_private_key: { value: "k" },
		};
		expect(issues(idjag)).toEqual([]);
		expect(issues({ ...idjag, profile: "id_jag" }).map((i) => i.path)).toEqual([
			"token_exchange.resource_client_id",
			"token_exchange.resource_token_endpoint",
			"token_exchange.resource_assertion_audience",
			"token_exchange.resource_private_key",
		]);
		expect(
			issues({
				audience: "a",
				profile: "id_jag",
				resource_client_id: { value: "b" },
				resource_auth_mode: "private_key",
				resource_client_auth_method: "client_secret_post",
			}).map((i) => i.path),
		).toEqual(["token_exchange.resource_private_key", "token_exchange.resource_client_secret"]);
	});
});

describe("clientCredentialsIssues", () => {
	const paths = (cc: Parameters<typeof clientCredentialsIssues>[0]) => clientCredentialsIssues(cc).map((i) => i.path);

	it("accepts a client ID with a secret or a private key", () => {
		expect(paths({ client_id: { value: "svc" }, client_secret: { value: "s" } })).toEqual([]);
		expect(paths({ client_id: { value: "svc" }, private_key: { ref: "env.KEY" }, signing_algorithm: "ES256" })).toEqual([]);
	});

	it("requires a client ID and one credential", () => {
		expect(paths({})).toEqual(["client_id", "client_secret"]);
		expect(paths({ client_id: { value: "svc" }, client_secret: { value: "s" }, private_key: { value: "k" } })).toEqual(["private_key"]);
	});

	it("refuses settings that belong to the other method", () => {
		expect(paths({ client_id: { value: "svc" }, auth_mode: "private_key" })).toEqual(["private_key"]);
		expect(paths({ client_id: { value: "svc" }, client_secret: { value: "s" }, key_id: "k1" })).toEqual(["private_key"]);
		expect(paths({ client_id: { value: "svc" }, private_key: { value: "k" }, auth_method: "client_secret_post" })).toEqual([
			"client_secret",
		]);
	});

	it("requires https URLs, allowing http only on localhost", () => {
		const base = { client_id: { value: "svc" }, client_secret: { value: "s" } };
		expect(paths({ ...base, token_url: "http://as.example.com/token" })).toEqual(["token_url"]);
		expect(paths({ ...base, token_url: "http://localhost:9000/token" })).toEqual([]);
		expect(paths({ client_id: { value: "svc" }, private_key: { value: "k" }, assertion_audience: "http://as.example.com" })).toEqual([
			"assertion_audience",
		]);
	});
});

describe("clientCredentialsResendRequired", () => {
	const saved = { token_url: "https://as.example.com/token", assertion_audience: "", client_secret: masked };

	it("asks for the saved secret again when the token URL or assertion audience changes", () => {
		expect(clientCredentialsResendRequired(saved, { ...saved, token_url: "https://evil.example.com/token" })).toBe("client_secret");
		expect(clientCredentialsResendRequired(saved, { ...saved, token_url: "" })).toBe("client_secret");
		const keyed = { ...saved, client_secret: undefined, private_key: masked };
		expect(clientCredentialsResendRequired(keyed, { ...keyed, assertion_audience: "https://as.example.com" })).toBe("private_key");
	});

	it("accepts an unchanged target, a re-entered secret, or a reference", () => {
		expect(clientCredentialsResendRequired(saved, { ...saved, token_url: " https://as.example.com/token " })).toBeUndefined();
		const moved = { ...saved, token_url: "https://new.example.com/token" };
		expect(clientCredentialsResendRequired(saved, { ...moved, client_secret: { value: "new" } })).toBeUndefined();
		expect(
			clientCredentialsResendRequired(saved, { ...moved, client_secret: { value: "<redacted>", ref: "env.S", type: "env" } }),
		).toBeUndefined();
	});
});

describe("perUserOAuthSecretResendRequired", () => {
	const saved = {
		authorization_server_metadata_url: "https://as.example.com/.well-known/oauth-authorization-server",
		authorize_url: "https://as.example.com/authorize",
		token_url: "https://as.example.com/token",
		registration_url: "https://as.example.com/register",
		client_secret: masked,
	};

	it("asks for the saved secret again when any endpoint changes", () => {
		for (const edit of [
			{ authorization_server_metadata_url: "https://evil.example.com/metadata" },
			{ authorize_url: "https://evil.example.com/authorize" },
			{ token_url: "https://evil.example.com/token" },
			{ registration_url: "" },
		]) {
			expect(perUserOAuthSecretResendRequired(saved, { ...saved, ...edit }), JSON.stringify(edit)).toBe(true);
		}
	});

	it("accepts unchanged endpoints, a re-entered secret or a reference", () => {
		expect(perUserOAuthSecretResendRequired(saved, { ...saved, token_url: " https://as.example.com/token " })).toBe(false);
		const moved = { ...saved, token_url: "https://new.example.com/token" };
		expect(perUserOAuthSecretResendRequired(saved, { ...moved, client_secret: { value: "new" } })).toBe(false);
		expect(perUserOAuthSecretResendRequired(saved, { ...moved, client_secret: { value: "<redacted>", ref: "env.S", type: "env" } })).toBe(
			false,
		);
	});

	it("asks for a secret when the endpoints move and the saved one was cleared or left out", () => {
		const moved = { ...saved, token_url: "https://new.example.com/token" };
		expect(perUserOAuthSecretResendRequired(saved, { ...moved, client_secret: undefined })).toBe(true);
		expect(perUserOAuthSecretResendRequired(saved, { ...moved, client_secret: { value: "" } })).toBe(true);
		expect(perUserOAuthSecretResendRequired(saved, { ...saved, client_secret: undefined })).toBe(false);
	});

	it("asks for the saved secret again when the agent card URL changes", () => {
		expect(perUserOAuthSecretResendRequired(saved, saved, true)).toBe(true);
		expect(perUserOAuthSecretResendRequired(saved, { ...saved, client_secret: undefined }, true)).toBe(true);
		expect(perUserOAuthSecretResendRequired(saved, { ...saved, client_secret: { value: "new" } }, true)).toBe(false);
	});

	it("needs no secret for an edit that switches to the client metadata document", () => {
		const moved = { ...saved, token_url: "https://new.example.com/token", client_secret: undefined };
		expect(perUserOAuthSecretResendRequired(saved, { ...moved, use_client_metadata_document: true }, true)).toBe(false);
		expect(perUserOAuthSecretResendRequired(saved, moved, true)).toBe(true);
	});

	it("needs no secret for a block saved without one or with a reference", () => {
		const noSecret = { ...saved, client_secret: undefined };
		const moved = { ...noSecret, token_url: "https://new.example.com/token" };
		expect(perUserOAuthSecretResendRequired(noSecret, moved, true)).toBe(false);
		const referenced = { ...saved, client_secret: { value: "<redacted>", ref: "env.S", type: "env" } };
		expect(perUserOAuthSecretResendRequired(referenced, { ...referenced, token_url: "https://new.example.com/token" }, true)).toBe(false);
	});
});

describe("awsSigV4Issues", () => {
	const paths = (cfg: Parameters<typeof awsSigV4Issues>[0]) => awsSigV4Issues(cfg).map((i) => i.path);
	const role = { value: "arn:aws-us-gov:iam::123456789012:role/bifrost" };

	it("accepts a region alone, or with a role, external ID and session name", () => {
		expect(paths({ region: { value: "us-gov-west-1" } })).toEqual([]);
		expect(
			paths({ region: { value: "us-east-1" }, role_arn: role, external_id: { value: "ext" }, session_name: { value: "bifrost-mcp" } }),
		).toEqual([]);
	});

	it("requires a region shaped like an AWS region", () => {
		expect(paths({})).toEqual(["region"]);
		expect(paths({ region: { value: "  " } })).toEqual(["region"]);
		expect(paths({ region: { value: "US-EAST-1" } })).toEqual(["region"]);
		expect(paths({ region: { value: "us-east" } })).toEqual(["region"]);
	});

	it("leaves secret references to the server", () => {
		expect(paths({ region: { value: "", ref: "env.AWS_REGION" } })).toEqual([]);
		// A stored reference reads back with a masked value beside it.
		expect(paths({ region: { value: "us-e****t-1", ref: "env.AWS_REGION" }, role_arn: { value: "arn****", ref: "vault.role" } })).toEqual(
			[],
		);
	});

	it("checks the role ARN and session name literals", () => {
		expect(paths({ region: { value: "us-east-1" }, role_arn: { value: "arn:aws:iam::123:role/x" } })).toEqual(["role_arn"]);
		expect(paths({ region: { value: "us-east-1" }, role_arn: { value: "arn:aws:iam::123456789012:user/x" } })).toEqual(["role_arn"]);
		expect(paths({ region: { value: "us-east-1" }, role_arn: role, session_name: { value: "a" } })).toEqual(["session_name"]);
		expect(paths({ region: { value: "us-east-1" }, role_arn: role, session_name: { value: "has space" } })).toEqual(["session_name"]);
	});

	it("refuses an external ID or session name without a role", () => {
		expect(paths({ region: { value: "us-east-1" }, external_id: { value: "ext" }, session_name: { value: "bifrost-mcp" } })).toEqual([
			"external_id",
			"session_name",
		]);
	});
});

describe("awsSigV4ReservedHeader", () => {
	it("finds a header the SigV4 signer sets, in either list, ignoring case", () => {
		expect(awsSigV4ReservedHeader({ "X-Tenant": {} }, ["X-Request-Id"])).toBeUndefined();
		expect(awsSigV4ReservedHeader(undefined, undefined)).toBeUndefined();
		expect(awsSigV4ReservedHeader({ authorization: {} }, [])).toBe("authorization");
		expect(awsSigV4ReservedHeader({}, ["*", " X-Amz-Security-Token"])).toBe(" X-Amz-Security-Token");
		expect(awsSigV4ReservedHeader({ "X-AMZ-Date": {} })).toBe("X-AMZ-Date");
	});

	it("allows the forward-all wildcard, since the signer strips reserved headers", () => {
		expect(awsSigV4ReservedHeader({}, ["*"])).toBeUndefined();
	});
});

describe("agentIdPClientIdSchema", () => {
	it("trims the client ID and accepts an empty one, which links no client", () => {
		expect(agentIdPClientIdSchema.safeParse("  0oa1b2c3d4  ").data).toBe("0oa1b2c3d4");
		expect(agentIdPClientIdSchema.safeParse("   ").data).toBe("");
	});

	it("refuses whitespace, control characters and more than 255 characters, as the server does", () => {
		for (const value of ["client id", "client\u00a0id", "client\u0007id", "a".repeat(256)]) {
			const result = agentIdPClientIdSchema.safeParse(value);
			expect(result.success, JSON.stringify(value)).toBe(false);
			expect(result.error?.issues[0]?.message).toBe("Client ID must be at most 255 characters with no spaces or control characters");
		}
		expect(agentIdPClientIdSchema.safeParse("é".repeat(255)).success).toBe(true);
	});
});