import { describe, expect, it } from "vitest";

import { aliasConfigSchema, modelProviderKeySchema, vertexKeyConfigSchema } from "./schemas";
import { parseVertexEndpointURL } from "../vertexEndpoint";
import { ProviderFormSchema } from "../schemas/providerForm";
import { DefaultNetworkConfig } from "@/lib/constants/config";

const secret = (value: string) => ({ value, ref: "" });
const base = { project_id: secret("my-project"), region: secret("us-central1") };
const audience = secret("//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/eks/providers/aws");

describe("Vertex custom endpoint", () => {
	it("preserves both serving methods and accepts the default method", () => {
		for (const method of [undefined, "raw_predict", "chat_completions"]) {
			const alias = {
				model_id: "gemma-custom-version",
				vertex_endpoint: { endpoint_id: "2222", format: "openai_chat", ...(method ? { method } : {}) },
			};
			expect(aliasConfigSchema.parse(alias)).toEqual(alias);
		}
	});
	it("rejects invalid IDs and unsupported methods before save", () => {
		for (const endpoint_id of ["", "a/b", "a:predict", "a?x=y", " a", "a%2fb"]) {
			expect(aliasConfigSchema.safeParse({ model_id: "custom", vertex_endpoint: { endpoint_id, format: "openai_chat" } }).success).toBe(
				false,
			);
		}
		expect(
			aliasConfigSchema.safeParse({
				model_id: "custom",
				vertex_endpoint: { endpoint_id: "2222", format: "openai_chat", method: "predict" },
			}).success,
		).toBe(false);
		for (const format of [undefined, "openai", "gemini"]) {
			expect(
				aliasConfigSchema.safeParse({ model_id: "custom", vertex_endpoint: { endpoint_id: "2222", format } }).success,
				String(format),
			).toBe(false);
		}
	});
	it("extracts endpoint ID, route, project and region from a pasted URL", () => {
		for (const route of [":rawPredict", ":streamRawPredict", "/chat/completions"]) {
			expect(
				parseVertexEndpointURL(
					`https://us-west1-aiplatform.googleapis.com/v1/projects/my-project/locations/us-west1/endpoints/2222${route}`,
				),
			).toEqual({
				endpoint: { endpoint_id: "2222", method: route === "/chat/completions" ? "chat_completions" : "raw_predict" },
				projectId: "my-project",
				region: "us-west1",
			});
		}
	});
	it("rejects unrecognized routes, hosts, query strings and fragments", () => {
		const url = "https://us-west1-aiplatform.googleapis.com/v1/projects/my-project/locations/us-west1/endpoints/2222:rawPredict";
		for (const value of [
			url.replace("https:", "http:"),
			url.replace("googleapis.com", "example.com"),
			url.replace(":rawPredict", ":predict"),
			`${url}?key=secret`,
			`${url}#fragment`,
			url.replace("locations/us-west1", "locations/us-central1"),
		]) {
			expect(parseVertexEndpointURL(value), value).toBeNull();
		}
	});
});

describe("vertexKeyConfigSchema, aws workload identity", () => {
	// The federation tab hides the JSON and API-key inputs, so a key saved from it with no
	// audience has no credentials at all and would silently fall back to ADC on the server.
	it("requires the audience when the AWS workload identity method is selected", () => {
		const result = vertexKeyConfigSchema.safeParse({ ...base, _auth_type: "aws_workload_identity" });
		expect(result.success).toBe(false);
		expect(result.error?.issues.map((issue) => issue.path.join("."))).toContain("aws_workload_identity.audience");
	});

	it("accepts a minimal federation block", () => {
		const result = vertexKeyConfigSchema.safeParse({
			...base,
			_auth_type: "aws_workload_identity",
			aws_workload_identity: { audience },
		});
		expect(result.success).toBe(true);
	});

	it("accepts the full federation block with an env-referenced role", () => {
		const result = vertexKeyConfigSchema.safeParse({
			...base,
			_auth_type: "aws_workload_identity",
			aws_workload_identity: {
				audience,
				service_account_email: secret("vertex@my-project.iam.gserviceaccount.com"),
				token_lifetime_seconds: 1800,
				aws_region: secret("us-east-1"),
				aws_role_arn: { value: "", ref: "env.VERTEX_AWS_ROLE_ARN" },
			},
		});
		expect(result.success).toBe(true);
	});

	it("bounds the impersonated token lifetime", () => {
		for (const token_lifetime_seconds of [599, 43201, 1800.5]) {
			const result = vertexKeyConfigSchema.safeParse({
				...base,
				_auth_type: "aws_workload_identity",
				aws_workload_identity: { audience, token_lifetime_seconds },
			});
			expect(result.success, `lifetime ${token_lifetime_seconds}`).toBe(false);
			expect(result.error?.issues.map((issue) => issue.path.join("."))).toContain("aws_workload_identity.token_lifetime_seconds");
		}
	});

	it("rejects a credentials JSON alongside a federation audience regardless of the selected tab", () => {
		const result = vertexKeyConfigSchema.safeParse({
			...base,
			_auth_type: "service_account_json",
			auth_credentials: secret('{"type":"service_account"}'),
			aws_workload_identity: { audience },
		});
		expect(result.success).toBe(false);
		expect(result.error?.issues.map((issue) => issue.path.join("."))).toContain("auth_credentials");
	});

	it("ignores an empty federation block left behind by a tab switch", () => {
		const result = vertexKeyConfigSchema.safeParse({
			...base,
			_auth_type: "service_account",
			aws_workload_identity: { audience: secret("") },
		});
		expect(result.success).toBe(true);
	});
});

describe("service tier on keys and aliases", () => {
	const key = { id: "k1", name: "vertex-priority", weight: 0, vertex_key_config: { ...base, auth_credentials: secret("env.CREDS") } };

	it("keeps a key tier, and null so a cleared tier reaches the update API", () => {
		expect(modelProviderKeySchema.parse({ ...key, service_tier: "priority" }).service_tier).toBe("priority");
		const cleared = modelProviderKeySchema.parse({ ...key, service_tier: null });
		expect(cleared).toHaveProperty("service_tier", null);
		expect(modelProviderKeySchema.safeParse({ ...key, service_tier: "provisioned" }).success).toBe(false);
	});

	it("keeps an alias tier override", () => {
		const alias = { model_id: "gemini-4-carbon", service_tier: "priority" };
		expect(aliasConfigSchema.parse(alias)).toEqual(alias);
		expect(aliasConfigSchema.safeParse({ model_id: "gemini-4-carbon", service_tier: "turbo" }).success).toBe(false);
	});
});

describe("Vertex bucket list", () => {
	it("keeps batch_gcs_config through validation so saving a key does not drop the list", () => {
		const batch_gcs_config = { buckets: [{ bucket_name: "team-batch", prefix: "jobs/" }, { bucket_name: "team-files" }] };
		const result = vertexKeyConfigSchema.safeParse({ ...base, batch_gcs_config });
		expect(result.success).toBe(true);
		expect(result.data?.batch_gcs_config).toEqual(batch_gcs_config);
	});

	it("rejects a bucket entry without a name", () => {
		const result = vertexKeyConfigSchema.safeParse({ ...base, batch_gcs_config: { buckets: [{ bucket_name: "" }] } });
		expect(result.success).toBe(false);
		expect(result.error?.issues.map((issue) => issue.path.join("."))).toContain("batch_gcs_config.buckets.0.bucket_name");
	});

	it("rejects an empty bucket name in the provider form too", () => {
		const form = (bucket_name: string) => ({
			selectedProvider: "vertex",
			isDirty: true,
			networkConfig: DefaultNetworkConfig,
			keys: [
				{
					id: "k1",
					name: "vertex",
					value: "",
					models: ["*"],
					weight: 1,
					vertex_key_config: { project_id: "my-project", region: "us-central1", batch_gcs_config: { buckets: [{ bucket_name }] } },
				},
			],
		});
		const result = ProviderFormSchema.safeParse(form(""));
		expect(result.success).toBe(false);
		expect(result.error?.issues.map((issue) => issue.path.join("."))).toContain(
			"keys.0.vertex_key_config.batch_gcs_config.buckets.0.bucket_name",
		);
		expect(ProviderFormSchema.safeParse(form("team-batch")).error?.issues.map((issue) => issue.path.join(".")) ?? []).not.toContain(
			"keys.0.vertex_key_config.batch_gcs_config.buckets.0.bucket_name",
		);
	});
});

// allow_any_bucket is set in config.json or through the API; the key form has no control for it.
// Saving the form for any other edit must send it back unchanged, or the key would start refusing
// virtual-key requests that name a bucket. Mirrors the Bedrock batch_s3_config cases.
describe("Vertex batch_gcs_config.allow_any_bucket", () => {
	it("survives a key form edit", () => {
		const key = {
			id: "k1",
			name: "renamed",
			models: ["*"],
			weight: 1,
			vertex_key_config: { ...base, batch_gcs_config: { allow_any_bucket: true } },
		};
		const parsed = modelProviderKeySchema.parse(key);
		expect(parsed.vertex_key_config?.batch_gcs_config).toEqual({ allow_any_bucket: true });
	});

	it("survives the provider form next to a bucket list", () => {
		const batch_gcs_config = { buckets: [{ bucket_name: "team-files", prefix: "uploads/" }], allow_any_bucket: false };
		const result = ProviderFormSchema.safeParse({
			selectedProvider: "vertex",
			isDirty: true,
			networkConfig: DefaultNetworkConfig,
			keys: [
				{
					id: "k1",
					name: "k",
					value: "",
					models: ["*"],
					weight: 1,
					vertex_key_config: { project_id: "my-project", region: "us-central1", batch_gcs_config },
				},
			],
		});
		expect(result.success, JSON.stringify(result.error?.issues)).toBe(true);
		expect(result.data?.keys?.[0]?.vertex_key_config?.batch_gcs_config).toEqual(batch_gcs_config);
	});
});
