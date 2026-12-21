import { describe, expect, it } from "vitest";
import { DefaultNetworkConfig } from "@/lib/constants/config";
import { ProviderFormSchema } from "@/lib/schemas/providerForm";

import { modelProviderKeySchema } from "./schemas";

// allow_any_bucket is set in config.json or through the API; the key form has no control for it
// yet. Saving the form for any other edit (a rename, a weight) must send it back unchanged, or the
// key would start refusing virtual-key requests that name a bucket.
describe("Bedrock batch_s3_config.allow_any_bucket", () => {
	const secret = (value: string) => ({ value, ref: "" });

	it("survives a key form edit", () => {
		const key = {
			id: "k1",
			name: "renamed",
			models: ["*"],
			weight: 1,
			bedrock_key_config: { region: secret("us-east-1"), batch_s3_config: { allow_any_bucket: true } },
		};
		const parsed = modelProviderKeySchema.parse(key);
		expect(parsed.bedrock_key_config?.batch_s3_config).toEqual({ allow_any_bucket: true });
	});

	it("survives the provider form next to a bucket list", () => {
		const batch_s3_config = { buckets: [{ bucket_name: "team-files", prefix: "uploads/" }], allow_any_bucket: false };
		const result = ProviderFormSchema.safeParse({
			selectedProvider: "bedrock",
			isDirty: true,
			networkConfig: DefaultNetworkConfig,
			keys: [
				{
					id: "k1",
					name: "k",
					value: "",
					models: ["*"],
					weight: 1,
					bedrock_key_config: { access_key: "", secret_key: "", region: "us-east-1", batch_s3_config },
				},
			],
		});
		expect(result.success, JSON.stringify(result.error?.issues)).toBe(true);
		expect(result.data?.keys?.[0]?.bedrock_key_config?.batch_s3_config).toEqual(batch_s3_config);
	});
});