import type { AgentGrant } from "@/lib/types/agents";

/**
 * The agent IDs a holder's grants name, as the grant editors hold them, without the other fields a
 * read carries (the holder's ID, timestamps).
 */
export function agentGrantIds(grants: Pick<AgentGrant, "agent_id">[] | null | undefined): string[] {
	return (grants ?? []).map((g) => g.agent_id);
}

/** Grants for a request body: one per agent, each naming the agent by ID. */
export function agentGrantsPayload(agentIds: string[] | undefined): AgentGrant[] {
	return (agentIds ?? []).map((agent_id) => ({ agent_id }));
}