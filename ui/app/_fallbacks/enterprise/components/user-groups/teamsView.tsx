import TeamsTable from "@/app/workspace/governance/views/teamsTable";
import FullPageLoader from "@/components/fullPageLoader";
import { LoadErrorView } from "@/components/loadErrorView";
import { useDebouncedValue } from "@/hooks/useDebounce";
import { parseAsSafeString } from "@/lib/queryParamsParser";
import { getErrorMessage, useGetTeamsQuery } from "@/lib/store";
import { showLoadError } from "@/lib/utils/loadError";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { parseAsInteger, parseAsString, useQueryStates } from "nuqs";
import { useEffect, useRef } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { pollWhileVisible } from "@/lib/store/polling";

const POLLING_INTERVAL = 5000;
const PAGE_SIZE = 25;

// The teams list is the only thing fetched here. Customer names ride along on
// each team row (`customer`) and the virtual-key tally is server-computed
// (`virtual_key_count`), so neither needs its own unpaginated list request; the
// customer picker in the sheet fetches its own page on open.
export function TeamsView() {
	const { t } = useTranslation("governance");
	const hasTeamsAccess = useRbac(RbacResource.Teams, RbacOperation.View);
	const shownErrorsRef = useRef(new Set<string>());

	const [urlState, setUrlState] = useQueryStates(
		{
			search: parseAsSafeString.withDefault(""),
			offset: parseAsInteger.withDefault(0),
			sort_by: parseAsString.withDefault(""),
			order: parseAsString.withDefault(""),
			selected_team: parseAsString.withDefault(""),
		},
		{ history: "push" },
	);

	const debouncedSearch = useDebouncedValue(urlState.search, 300);

	const {
		data: teamsData,
		error: teamsError,
		isLoading: teamsLoading,
		refetch: refetchTeams,
	} = useGetTeamsQuery(
		{
			limit: PAGE_SIZE,
			offset: urlState.offset,
			search: debouncedSearch || undefined,
			sort_by: urlState.sort_by || undefined,
			order: urlState.order === "desc" ? "desc" : urlState.order === "asc" ? "asc" : undefined,
		},
		{
			skip: !hasTeamsAccess,
			// Hold the poll and the focus refetch while the team sheet is open so a refetch
			// can't reset the form under an in-progress edit.
			...pollWhileVisible(urlState.selected_team ? 0 : POLLING_INTERVAL),
		},
	);

	const teamsTotal = teamsData?.total_count ?? 0;

	// Snap offset back when total shrinks past current page (e.g. delete last item on last page)
	useEffect(() => {
		if (!teamsData || urlState.offset < teamsTotal) return;
		setUrlState({ offset: teamsTotal === 0 ? 0 : Math.floor((teamsTotal - 1) / PAGE_SIZE) * PAGE_SIZE });
	}, [teamsTotal, urlState.offset]);

	useEffect(() => {
		if (!teamsError) {
			shownErrorsRef.current.clear();
			return;
		}
		const errorKey = `${!!teamsError}`;
		if (shownErrorsRef.current.has(errorKey)) return;
		shownErrorsRef.current.add(errorKey);
		toast.error(t("teams.loadFailed", { message: getErrorMessage(teamsError) }));
	}, [teamsError]);

	if (teamsLoading) {
		return <FullPageLoader />;
	}

	if (showLoadError(teamsError, teamsData)) {
		return <LoadErrorView entity="teams" error={teamsError} onRetry={() => void refetchTeams()} testId="teams-load-error" />;
	}

	return (
		<TeamsTable
			teams={teamsData?.teams || []}
			totalCount={teamsData?.total_count || 0}
			search={urlState.search}
			debouncedSearch={debouncedSearch}
			onSearchChange={(val) => setUrlState({ search: val || null, offset: 0 }, { history: "replace" })}
			offset={urlState.offset}
			limit={PAGE_SIZE}
			onOffsetChange={(newOffset) => setUrlState({ offset: newOffset })}
			sortBy={urlState.sort_by}
			order={urlState.order}
			onSortChange={(sortBy, order) => setUrlState({ sort_by: sortBy || null, order: order || null, offset: 0 })}
			selectedTeamId={urlState.selected_team || null}
			onTeamAdd={() => setUrlState({ selected_team: "new" })}
			onTeamSelect={(team) => {
				setUrlState({ selected_team: team?.id ?? null });
			}}
			onDialogClose={() => setUrlState({ selected_team: null })}
		/>
	);
}