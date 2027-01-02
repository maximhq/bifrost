import type { AgentUpstreamAuth } from "@/lib/types/agents";
import { describe, expect, it } from "vitest";
import { isAuthComplete, normalizeAuth } from "./agentAuthFields";

const signed: AgentUpstreamAuth = {
	type: "aws_sigv4",
	headers: { "x-bf-vk": { value: "", ref: "env.AGENT_VK", type: "env" } },
	aws_sigv4: { region: { value: "us-east-1" }, external_id: { value: "left over" } },
	advanced: true,
};

describe("normalizeAuth", () => {
	it("sends the signing block and extra headers, without settings that need a role", () => {
		expect(normalizeAuth(signed)).toEqual({
			type: "aws_sigv4",
			headers: signed.headers,
			aws_sigv4: { region: { value: "us-east-1" }, service: "bedrock-agentcore" },
			advanced: true,
		});
	});

	it("drops the signing block for every other type", () => {
		expect(normalizeAuth({ ...signed, type: "headers" })?.aws_sigv4).toBeUndefined();
	});
});

describe("isAuthComplete", () => {
	it("needs a valid region and no header the signer sets", () => {
		const region = (value: string) => ({ region: { value } });
		expect(isAuthComplete({ ...signed, aws_sigv4: region("us-east-1") })).toBe(true);
		expect(isAuthComplete({ ...signed, aws_sigv4: region("") })).toBe(false);
		expect(isAuthComplete({ ...signed, aws_sigv4: region("oregon") })).toBe(false);
		expect(isAuthComplete({ ...signed, aws_sigv4: region("us-east-1"), headers: { Authorization: { value: "x" } } })).toBe(false);
	});

	it("leaves the other types to the server", () => {
		expect(isAuthComplete({ type: "headers" })).toBe(true);
	});
});