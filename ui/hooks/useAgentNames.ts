import { useGetAgentsQuery } from "@/lib/store/apis/agentsApi";
import { useMemo } from "react";

/**
 * Each agent's current name by ID, read from the agents list. Grants name an agent by ID, so a view
 * shows the name from here; an agent the list does not hold, or every agent while the list loads or
 * when the caller cannot read it, has no entry, and the view falls back to the ID.
 */
export function useAgentNames(options?: { skip?: boolean }): Map<string, string> {
	const { data } = useGetAgentsQuery(undefined, { skip: options?.skip });
	return useMemo(() => new Map((data?.agents ?? []).map((agent) => [agent.id, agent.name])), [data]);
}