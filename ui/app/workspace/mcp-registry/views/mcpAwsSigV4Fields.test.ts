import { describe, expect, it } from "vitest";
import { awsSigV4FormValues } from "./mcpAwsSigV4Fields";

describe("awsSigV4FormValues", () => {
	it("seeds the stored block, defaulting the service", () => {
		const region = { value: "us-e****t-1", ref: "env.AWS_REGION", type: "env" as const };
		expect(awsSigV4FormValues({ region })).toEqual({
			region,
			service: "bedrock-agentcore",
			role_arn: undefined,
			external_id: undefined,
			session_name: undefined,
		});
		expect(awsSigV4FormValues(undefined).service).toBe("bedrock-agentcore");
	});
});