import { useGetRelaysQuery } from "@/lib/store/apis/relaysApi";
import { useMemo } from "react";

/**
 * Each relay's current name by ID, read from the relays list. Grants name a relay by ID, so a view
 * shows the name from here; a relay the list does not hold, or every relay while the list loads or
 * when the caller cannot read it, has no entry, and the view falls back to the ID.
 */
export function useRelayNames(options?: { skip?: boolean }): Map<string, string> {
	const { data } = useGetRelaysQuery(undefined, { skip: options?.skip });
	return useMemo(() => new Map((data?.relays ?? []).map((relay) => [relay.id, relay.name])), [data]);
}