import { describe, expect, it } from "vitest";
import { ProviderFormSchema } from "@/lib/schemas/providerForm";
import { modelProviderKeySchema } from "@/lib/types/schemas";

import {
	applyAuthMethod,
	parseEvalConcurrencyInput,
	stripAnthropicAuthDiscriminator,
	stripDatabricksAuthDiscriminator,
	stripOAuthAuthDiscriminator,
} from "./providerKeyForm.utils";

const pair = { client_id: { value: "sp-id" }, client_secret: { value: "sp-secret" } };
const workspace_url = { value: "https://dbc-1234abcd-5678.cloud.databricks.com" };

describe("stripDatabricksAuthDiscriminator", () => {
	it("never persists the UI-only discriminator", () => {
		const out = stripDatabricksAuthDiscriminator({ workspace_url, _auth_type: "pat" });
		expect(out).not.toHaveProperty("_auth_type");
	});

	it("drops the service principal when the token method was chosen explicitly", () => {
		const out = stripDatabricksAuthDiscriminator({ workspace_url, _auth_type: "pat", ...pair });
		expect(out.client_id).toBeUndefined();
		expect(out.client_secret).toBeUndefined();
	});

	it("keeps the service principal when the OAuth M2M method was chosen", () => {
		const out = stripDatabricksAuthDiscriminator({ workspace_url, _auth_type: "oauth_m2m", ...pair });
		expect(out.client_id).toEqual(pair.client_id);
		expect(out.client_secret).toEqual(pair.client_secret);
	});

	// The discriminator is only seeded on mount and after the key resolves; an edit whose
	// discriminator went missing must not silently strip a valid M2M key's credentials.
	it("keeps a complete service principal when the discriminator is absent", () => {
		const out = stripDatabricksAuthDiscriminator({ workspace_url, ...pair });
		expect(out.client_id).toEqual(pair.client_id);
		expect(out.client_secret).toEqual(pair.client_secret);
	});

	it("drops an incomplete service principal when the discriminator is absent", () => {
		const out = stripDatabricksAuthDiscriminator({ workspace_url, client_id: pair.client_id });
		expect(out.client_id).toBeUndefined();
		expect(out.client_secret).toBeUndefined();
	});
});

describe("stripOAuthAuthDiscriminator", () => {
	const tokenUrl = { value: "https://idp.example.com/oauth2/token" };
	const cc = {
		grant_type: "client_credentials" as const,
		token_url: tokenUrl,
		client_id: { value: "id" },
		client_secret: { value: "secret" },
	};

	it("drops the whole block on the API key method", () => {
		expect(stripOAuthAuthDiscriminator({ _auth_type: "api_key", ...cc })).toBeUndefined();
	});

	it("never persists the UI-only discriminator", () => {
		const out = stripOAuthAuthDiscriminator({ _auth_type: "oauth", ...cc });
		expect(out).not.toHaveProperty("_auth_type");
		expect(out?.client_secret).toEqual({ value: "secret" });
	});

	// The discriminator is only seeded on mount and after the key resolves; an edit whose
	// discriminator went missing must not silently drop a valid OAuth key.
	it("keeps a complete block when the discriminator is absent", () => {
		expect(stripOAuthAuthDiscriminator(cc)?.client_id).toEqual({ value: "id" });
	});

	it("drops an incomplete block when the discriminator is absent", () => {
		expect(stripOAuthAuthDiscriminator({ grant_type: "client_credentials", token_url: tokenUrl })).toBeUndefined();
	});

	it("sends only the fields of the chosen grant", () => {
		const out = stripOAuthAuthDiscriminator({
			_auth_type: "oauth",
			...cc,
			private_key: { value: "pem" },
			issuer: "i",
			signing_algorithm: "RS256",
			assertion_lifetime_seconds: 300,
			scopes: [],
			audience: "",
		});
		expect(out).toEqual({
			grant_type: "client_credentials",
			token_url: tokenUrl,
			client_id: { value: "id" },
			client_secret: { value: "secret" },
		});

		const jwt = stripOAuthAuthDiscriminator({
			_auth_type: "oauth",
			grant_type: "jwt_bearer",
			token_url: tokenUrl,
			private_key: { value: "pem" },
			issuer: "i",
			audience: "a",
			client_id: { value: "id" },
			auth_style: "body",
		});
		expect(jwt).toEqual({ grant_type: "jwt_bearer", token_url: tokenUrl, private_key: { value: "pem" }, issuer: "i", audience: "a" });
	});
});

// The update API keeps every field the payload omits. Switching auth methods therefore has to
// say explicitly what it is clearing: an empty value on the OAuth path, a null section on the
// API-key path. Otherwise a stored static key survives the switch and, since resolveKey prefers
// it, keeps being sent until it expires.
describe("applyAuthMethod", () => {
	const tokenUrl = { value: "https://idp.example.com/oauth2/token" };
	const oauth = {
		_auth_type: "oauth" as const,
		grant_type: "client_credentials" as const,
		token_url: tokenUrl,
		client_id: { value: "id" },
		client_secret: { value: "secret" },
	};

	it("sends an explicit empty value on the OAuth path", () => {
		const out = applyAuthMethod({ name: "k", value: undefined, oauth_key_config: oauth }, true);
		expect(out.value).toEqual({ value: "" });
		expect(out.oauth_key_config).toEqual({
			grant_type: "client_credentials",
			token_url: tokenUrl,
			client_id: { value: "id" },
			client_secret: { value: "secret" },
		});
	});

	it("sends an explicit null section on the API-key path when editing", () => {
		const out = applyAuthMethod({ name: "k", value: { value: "sk" }, oauth_key_config: { ...oauth, _auth_type: "api_key" } }, true);
		expect(out.value).toEqual({ value: "sk" });
		expect(out.oauth_key_config).toBeNull();
	});

	it("omits the section on the API-key path when creating", () => {
		const out = applyAuthMethod({ name: "k", value: { value: "sk" }, oauth_key_config: { _auth_type: "api_key" } }, false);
		expect(out).not.toHaveProperty("oauth_key_config");
	});

	it("leaves a key without the section alone", () => {
		const out = applyAuthMethod({ name: "k", value: { value: "sk" } }, true);
		expect(out).toEqual({ name: "k", value: { value: "sk" } });
	});

	it("sends the trimmed CoreWeave Forge project", () => {
		const out = applyAuthMethod({ name: "k", value: { value: "sk" }, coreweave_forge_key_config: { project: " team/proj " } }, true);
		expect(out.coreweave_forge_key_config).toEqual({ project: "team/proj" });
	});

	it("clears a CoreWeave Forge project with an explicit null when editing", () => {
		const blank = applyAuthMethod({ name: "k", value: { value: "sk" }, coreweave_forge_key_config: { project: "  " } }, true);
		expect(blank.coreweave_forge_key_config).toBeNull();
		const unset = applyAuthMethod({ name: "k", value: { value: "sk" }, coreweave_forge_key_config: undefined }, true);
		expect(unset.coreweave_forge_key_config).toBeNull();
	});

	it("omits an empty CoreWeave Forge project on create", () => {
		const out = applyAuthMethod({ name: "k", value: { value: "sk" }, coreweave_forge_key_config: undefined }, false);
		expect("coreweave_forge_key_config" in out).toBe(false);
	});
});
// Every auth tab that does not use the static key has the same problem the OAuth tab solves
// above: the update API keeps an omitted value, so the tab switch has to send an explicit empty
// one or the stored token survives and the server keeps preferring it.
describe("applyAuthMethod clears the static key for the other providers' tabs", () => {
	const endpoint = { value: "https://res.openai.azure.com" };
	const cases: [string, string, Record<string, unknown>][] = [
		[
			"azure entra id",
			"azure_key_config",
			{ _auth_type: "entra_id", endpoint, client_id: { value: "c" }, client_secret: { value: "s" }, tenant_id: { value: "t" } },
		],
		["azure default credential", "azure_key_config", { _auth_type: "default_credential", endpoint }],
		["databricks oauth m2m", "databricks_key_config", { _auth_type: "oauth_m2m", workspace_url, ...pair }],
		["bedrock iam role", "bedrock_key_config", { _auth_type: "iam_role", region: { value: "us-east-1" } }],
		["bedrock explicit", "bedrock_key_config", { _auth_type: "explicit", access_key: { value: "a" }, secret_key: { value: "s" } }],
		["bedrock mantle iam role", "bedrock_mantle_key_config", { _auth_type: "iam_role", region: { value: "us-east-1" } }],
		["sagemaker iam role", "sagemaker_key_config", { _auth_type: "iam_role", region: { value: "us-east-1" } }],
		["sagemaker explicit", "sagemaker_key_config", { _auth_type: "explicit", access_key: { value: "a" }, secret_key: { value: "s" } }],
		["vertex service account", "vertex_key_config", { _auth_type: "service_account", project_id: { value: "p" } }],
	];

	it.each(cases)("sends an explicit empty value on the %s tab", (_name, section, block) => {
		const out = applyAuthMethod({ name: "k", value: undefined, [section]: block }, true);
		expect(out.value).toEqual({ value: "" });
		expect(out[section]).not.toHaveProperty("_auth_type");
	});

	it("keeps the value on the static-key tabs", () => {
		const azure = applyAuthMethod({ name: "k", value: { value: "sk" }, azure_key_config: { _auth_type: "api_key", endpoint } }, true);
		expect(azure.value).toEqual({ value: "sk" });
		expect(azure.azure_key_config).toEqual({ endpoint });
		const databricks = applyAuthMethod(
			{ name: "k", value: { value: "dapi" }, databricks_key_config: { _auth_type: "pat", workspace_url, ...pair } },
			true,
		);
		expect(databricks.value).toEqual({ value: "dapi" });
		expect(databricks.databricks_key_config).toEqual({ workspace_url });
	});

	it("keeps a pre-minted SageMaker bearer token on its tab", () => {
		const region = { value: "us-east-1" };
		const out = applyAuthMethod(
			{ name: "k", value: { value: "sagemaker-api-key-abc" }, sagemaker_key_config: { _auth_type: "api_key", region } },
			true,
		);
		expect(out.value).toEqual({ value: "sagemaker-api-key-abc" });
		expect(out.sagemaker_key_config).toEqual({ region });
	});

	// The discriminator is only seeded on mount and after the key resolves; with none, the form
	// has said nothing about the method and must not clear a key it did not touch.
	it("leaves the value alone when no method was chosen", () => {
		const out = applyAuthMethod({ name: "k", value: undefined, azure_key_config: { endpoint } }, true);
		expect(out.value).toBeUndefined();
	});
});

// Workload identity and the static key are alternatives on anthropic keys: the payload carries
// exactly one of them, and of the identity source only the field its type needs.
describe("applyAuthMethod with anthropic_key_config", () => {
	const ids = {
		federation_rule_id: { value: "fdrl_01" },
		organization_id: { value: "00000000-0000-4000-8000-000000000000" },
		service_account_id: { value: "svac_01" },
	};
	const tokenFile = { value: "/var/run/secrets/anthropic/token" };
	const token = { value: "", ref: "env.ANTHROPIC_IDENTITY_TOKEN", type: "env" as const };
	const wif = (extra: Record<string, unknown>) => ({ _auth_type: "workload_identity" as const, workload_identity: { ...ids, ...extra } });

	it("drops workload_identity on the API key method", () => {
		const block = {
			_auth_type: "api_key" as const,
			workload_identity: { ...ids, identity_source: { type: "file" as const, path: tokenFile } },
		};
		const edited = applyAuthMethod({ name: "k", value: { value: "sk-ant" }, anthropic_key_config: block }, true);
		expect(edited.value).toEqual({ value: "sk-ant" });
		expect(edited.anthropic_key_config).toBeNull();
		const created = applyAuthMethod({ name: "k", value: { value: "sk-ant" }, anthropic_key_config: block }, false);
		expect(created).not.toHaveProperty("anthropic_key_config");
	});

	// Switching to workload identity clears the form's value, and the update API keeps an omitted
	// one, so the cleared value goes out as an explicit empty one.
	it("sends an explicit empty value on the workload identity method", () => {
		const out = applyAuthMethod(
			{ name: "k", value: undefined, anthropic_key_config: wif({ identity_source: { type: "file", path: tokenFile } }) },
			true,
		);
		expect(out.value).toEqual({ value: "" });
		expect(out.anthropic_key_config).toEqual({ workload_identity: { ...ids, identity_source: { type: "file", path: tokenFile } } });
	});

	// A stored key can carry both a value and the block (through the API or config.json), and the
	// server keeps using the value. Saving it without switching tabs, a rename say, must not delete
	// the credential in use; the same rule the OAuth tab follows.
	it("keeps a value the form still holds on the workload identity method", () => {
		const out = applyAuthMethod(
			{
				name: "renamed",
				value: { value: "sk-a************************tic1" },
				anthropic_key_config: wif({ identity_source: { type: "file", path: tokenFile } }),
			},
			true,
		);
		expect(out.value).toEqual({ value: "sk-a************************tic1" });
		expect(out.anthropic_key_config).toEqual({ workload_identity: { ...ids, identity_source: { type: "file", path: tokenFile } } });
		const oauth = applyAuthMethod(
			{
				name: "renamed",
				value: { value: "sk-o" },
				oauth_key_config: { _auth_type: "oauth", grant_type: "client_credentials", token_url: { value: "https://idp" } },
			},
			true,
		);
		expect(oauth.value).toEqual({ value: "sk-o" });
	});

	it("sends only the field the source type needs", () => {
		const both = { path: tokenFile, token };
		const file = applyAuthMethod({ name: "k", anthropic_key_config: wif({ identity_source: { type: "file", ...both } }) }, false);
		expect(file.anthropic_key_config).toEqual({ workload_identity: { ...ids, identity_source: { type: "file", path: tokenFile } } });
		const tok = applyAuthMethod({ name: "k", anthropic_key_config: wif({ identity_source: { type: "inline", ...both } }) }, false);
		expect(tok.anthropic_key_config).toEqual({ workload_identity: { ...ids, identity_source: { type: "inline", token } } });
	});

	it("drops a blank workspace ID and keeps a set one", () => {
		const blank = stripAnthropicAuthDiscriminator(
			wif({ workspace_id: { value: "", ref: "" }, identity_source: { type: "file", path: tokenFile } }),
		);
		expect(blank?.workload_identity).not.toHaveProperty("workspace_id");
		const workspace = { value: "", ref: "env.ANTHROPIC_WORKSPACE_ID", type: "env" as const };
		const set = stripAnthropicAuthDiscriminator(wif({ workspace_id: workspace, identity_source: { type: "file", path: tokenFile } }));
		expect(set?.workload_identity?.workspace_id).toEqual(workspace);
	});

	it("never persists the UI-only discriminator", () => {
		const out = stripAnthropicAuthDiscriminator(wif({ identity_source: { type: "inline", token } }));
		expect(out).not.toHaveProperty("_auth_type");
		expect(out?.workload_identity?.identity_source).toEqual({ type: "inline", token });
	});

	// The discriminators are only seeded on mount and after the key resolves; an edit whose
	// discriminator went missing must not silently drop a stored federation key.
	it("keeps a complete block when the discriminator is absent", () => {
		const out = applyAuthMethod(
			{
				name: "k",
				value: { value: "" },
				anthropic_key_config: { workload_identity: { ...ids, identity_source: { type: "inline", token } } },
			},
			true,
		);
		expect(out.anthropic_key_config).toEqual({ workload_identity: { ...ids, identity_source: { type: "inline", token } } });
		expect(out.value).toEqual({ value: "" });
	});

	it("drops an incomplete block when the discriminator is absent", () => {
		expect(stripAnthropicAuthDiscriminator({ workload_identity: { ...ids } })).toBeUndefined();
		expect(
			stripAnthropicAuthDiscriminator({ workload_identity: { ...ids, identity_source: { type: "inline", path: tokenFile } } }),
		).toBeUndefined();
	});
});
describe("parseEvalConcurrencyInput", () => {
	it("keeps what was typed, so the form can reject a decimal instead of saving a truncated limit", () => {
		expect(parseEvalConcurrencyInput("12.5")).toBe(12.5);
		expect(parseEvalConcurrencyInput("3")).toBe(3);
	});

	it("reads an empty field as null, which clears the stored value", () => {
		expect(parseEvalConcurrencyInput("")).toBeNull();
		expect(parseEvalConcurrencyInput("   ")).toBeNull();
	});

	it("is refused above the 256 the provider key API accepts, before the form submits", () => {
		const key = (eval_concurrency: number) => ({
			id: "k1",
			name: "k",
			value: { value: "sk-test", ref: "" },
			models: ["*"],
			weight: 1,
			use_for_evals: true,
			eval_concurrency,
		});
		expect(modelProviderKeySchema.safeParse(key(256)).success).toBe(true);
		expect(modelProviderKeySchema.safeParse(key(257)).success).toBe(false);
		const form = (eval_concurrency: number) =>
			ProviderFormSchema.safeParse({
				selectedProvider: "openai",
				isDirty: true,
				keys: [{ id: "k1", name: "k", value: "sk-test", models: ["*"], weight: 1, use_for_evals: true, eval_concurrency }],
			});
		expect(form(256).success).toBe(true);
		expect(form(257).success).toBe(false);
	});
});