// Searchable A2A agent selector. Options carry the agent's ID as their value
// and its name as their label. The agents endpoint returns the full
// registration list in one call, so search filters client-side rather than
// re-querying per keystroke.

import {
	EntitySelector,
	type EntitySelectorCommonProps,
	type EntitySelectorModeProps,
	useEntitySelectorSearch,
} from "@/components/entitySelectors/entitySelector";
import { useGetAgentsQuery } from "@/lib/store";
import { useMemo } from "react";
import { useTranslation } from "react-i18next";

export type AgentSelectorProps = EntitySelectorCommonProps & EntitySelectorModeProps;

export function AgentSelector(props: AgentSelectorProps) {
	const { t } = useTranslation("common");
	const { open, setOpen, setSearch, debouncedSearch } = useEntitySelectorSearch();

	const { data, isFetching, isError } = useGetAgentsQuery();

	const options = useMemo(() => {
		const needle = debouncedSearch.trim().toLowerCase();
		return (data?.agents ?? [])
			.filter((agent) => !needle || agent.name.toLowerCase().includes(needle))
			.map((agent) => ({
				value: agent.id,
				label: agent.name,
				// Surfaces the two states that change what a grant means: an open
				// agent needs none, a disabled one will not answer.
				description: agent.allow_by_default ? t("agentGrants.openToAll") : agent.enabled ? undefined : t("agentGrants.disabled"),
			}));
	}, [data, debouncedSearch, t]);

	return (
		<EntitySelector
			{...props}
			entityLabel="agent"
			entityLabelPlural="agents"
			options={options}
			isFetching={isFetching}
			isError={isError}
			open={open}
			onOpenChange={setOpen}
			onSearchChange={setSearch}
			isSearching={false}
			debouncedSearch={debouncedSearch}
		/>
	);
}