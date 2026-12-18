import { describe, expect, it } from "vitest";
import { agentGrantIds, agentGrantsPayload } from "./agentGrants";

describe("agentGrants", () => {
	it("keeps only the agent ID of a grant read back, so the payload names each agent by ID", () => {
		const read = [
			{ virtual_key_id: "vk-1", agent_id: "agent-a", created_at: "2026-01-01T00:00:00Z" },
			{ virtual_key_id: "vk-1", agent_id: "agent-b", created_at: "2026-01-01T00:00:00Z" },
		];
		expect(agentGrantIds(read)).toEqual(["agent-a", "agent-b"]);
		expect(agentGrantsPayload(agentGrantIds(read))).toEqual([{ agent_id: "agent-a" }, { agent_id: "agent-b" }]);
	});

	it("reads no grants as an empty list, and sends an empty list for none", () => {
		expect(agentGrantIds(undefined)).toEqual([]);
		expect(agentGrantIds(null)).toEqual([]);
		expect(agentGrantsPayload(undefined)).toEqual([]);
		expect(agentGrantsPayload([])).toEqual([]);
	});
});